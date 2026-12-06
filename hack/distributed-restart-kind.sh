#!/usr/bin/env bash
# Runs the whole-job restart of a distributed MLTrainingJob through the faults the design names, on a throwaway kind
# cluster `rst` built from this tree, and deletes it at the end (KEEP=1 keeps it).
#
# The design is docs/superpowers/specs/2026-11-01-distributed-restart-design.md; the cases are its kind rows, and
# experiments/distributed-restart/score_kind.py reads the evidence this writes to hack/distributed-restart-kind-<UTC>/.
# Usage: hack/distributed-restart-kind.sh [case ...]
#   (default: reference rank-failed stale-workload deactivated node-lost; node-lost removes a node, so it runs last)
#   cut-writer and its negative control cut-writer-early each remove a node too, so each runs on a cluster of its own:
#   hack/distributed-restart-kind.sh reference cut-writer
#   hack/distributed-restart-kind.sh reference cut-writer-early
# STORAGE=nfs runs the nfs-* cases on a cluster `rstnfs` whose ranks share the volume only through an NFS-Ganesha server
# Pod, mounted by each worker's kernel client with the options AWS recommends for EFS:
#   STORAGE=nfs hack/distributed-restart-kind.sh reference nfs-kill-before-fsync ...
set -uo pipefail
# Clusters are created and deleted through kind-owned, so a cluster this run did not create is never deleted.
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/lib/kind-owned.sh" || exit 2
cd "$(dirname "$0")/.." || exit 1

STORAGE=${STORAGE:-hostpath}
CLUSTER=rst
[ "$STORAGE" = nfs ] && CLUSTER=rstnfs
CONTEXT=kind-$CLUSTER
NS=rst
SYS=gpu-platform-control-plane-system
TAG=rst
IMG=distributed-restart:torch251
KUEUE_VERSION=v0.18.3
CERT_MANAGER_VERSION=v1.21.1
STEPS=20
CASE_BUDGET=420
# The rendezvous cases run with the paid session's settings: the join bounded by 600 s, everything after it by 60 s.
RDZV_TIMEOUT=600
COLL_TIMEOUT=60
# How long after attempt 2's first rank started its peer is let in: most of the 600 s, and far past the 60 s.
LATE_JOIN=420
# The paid session's case budget, from the job's creation; each rendezvous case is built to end inside it.
PAID_BUDGET=720
# How long the harness waits for a rendezvous case to end, past the 600 s a peer that never comes takes.
RDZV_WAIT=900
# A commit whose train.py the workload image carries instead of the tree's, to show what a case does without a fix.
# Built under a tag of its own, so the tree's image under IMG is never overwritten by an older trainer.
TRAINER_REV=${TRAINER_REV:-}
OUT=hack/distributed-restart-kind-$(date -u +%Y%m%dT%H%M%SZ)
LOG=$OUT/log.txt
mkdir -p "$OUT"
SHARED=""
if [ "$STORAGE" = hostpath ]; then
  # The ranks write as root inside the kind nodes, so the host directory is emptied from a node before it is removed.
  SHARED=$(mktemp -d "${TMPDIR:-/tmp}/rst-shared-XXXXXX")
  chmod 777 "$SHARED"
fi
# The NFS server's export, a directory on the control-plane node's /var, which kind backs with a host volume: ganesha's
# VFS layer needs file handles, and the container's overlay root file system gives none.
EXPORT=/var/local/rstnfs-export
# NFS-Ganesha 4.0.8, the userspace server inside the sig-storage nfs-provisioner image, pinned by digest; it is run as a
# plain server with the config below, not as a provisioner, and it needs no nfsd module on the host.
GANESHA_IMG=registry.k8s.io/sig-storage/nfs-provisioner@sha256:c825f3d5e28bde099bd7a3daace28772d412c9157ad47fa752a9ad0baafc118d
# The options AWS recommends for mounting EFS on Linux (docs.aws.amazon.com/efs/latest/ug/mounting-fs-nfs-mount-settings.html,
# read 2026-11-01); attribute caching is left at the kernel's defaults, as that page advises.
EFS_OPTS="nfsvers=4.1 rsize=1048576 wsize=1048576 hard timeo=600 retrans=2 noresvport"
# The provocation: the same, with directory and file attributes cached for ten minutes, so a name a node once found absent
# stays absent to it for the whole case.
LONG_OPTS="$EFS_OPTS actimeo=600"
# The probers' discovery claim: nothing cached, so a prober finds a checkpoint directory as soon as the server has it,
# whatever it looked up before, and its listings never touch the cache of the claim under test.
FRESH_OPTS="$EFS_OPTS lookupcache=none actimeo=0"
DELEG=/sys/module/nfsv4/parameters/directory_delegations
DELEG_WAS=""
# set_deleg writes the host kernel's parameter from a throwaway privileged container: kind nodes mount /sys read-only,
# and the parameter is the host's either way.
set_deleg() { docker run --rm --privileged --network none --entrypoint sh "$IMG" -c "echo $1 > $DELEG"; }

CASES=("$@")
[ ${#CASES[@]} -gt 0 ] || CASES=(reference rank-failed stale-workload deactivated node-lost)

log() { echo -e "$(date -u +%H:%M:%S) $*" | tee -a "$LOG"; }
k() { kubectl --context "$CONTEXT" "$@"; }
now() { python3 -c 'import datetime;print(datetime.datetime.now(datetime.timezone.utc).isoformat(timespec="milliseconds"))'; }
COLLECTORS=()
PAUSED=""
cleanup() {
  for p in "${COLLECTORS[@]}"; do kill "$p" 2>>"$LOG"; done
  [ -n "${SAMPLER:-}" ] && { kill "$SAMPLER" 2>>"$LOG" || log "cleanup: sampler $SAMPLER not killed"; }
  # A paused node container cannot be deleted cleanly, and left paused it holds its memory after the run.
  [ -n "$PAUSED" ] && { docker unpause "$PAUSED" >>"$LOG" 2>&1 || log "cleanup: unpause $PAUSED failed"; }
  if [ "$STORAGE" = hostpath ]; then
    # Any running worker will do, since they all mount the same directory; a case may have killed one of them.
    # Only inside nodes this run created: a same-named cluster's workers are someone else's to empty.
    local emptied="" n
    [ -f "$KO_MARK" ] || log "cleanup: no ownership marker, so no node's /shared is touched"
    for n in "$CLUSTER-worker" "$CLUSTER-worker2" "$CLUSTER-worker3"; do
      [ -f "$KO_MARK" ] && grep -qx "node=$(docker inspect -f '{{.Id}}' "$n" 2>>"$LOG")" "$KO_MARK" || continue
      [ "$(docker inspect -f '{{.State.Running}}' "$n" 2>>"$LOG")" = true ] || continue
      docker exec "$n" sh -c 'find /shared -mindepth 1 -delete' >>"$LOG" 2>&1 && { emptied=$n; break; }
    done
    [ -n "$emptied" ] || log "cleanup: emptying /shared failed: no running worker could"
    rmdir "$SHARED" 2>>"$LOG" || log "cleanup: $SHARED not removed"
  fi
  # The parameter belongs to the host's kernel, not to the cluster, so it is put back whether or not the cluster stays.
  if [ -n "$DELEG_WAS" ]; then
    set_deleg "$DELEG_WAS" >>"$LOG" 2>&1 || log "cleanup: restoring $DELEG to $DELEG_WAS FAILED"
    log "cleanup: $DELEG is now $(cat "$DELEG" 2>&1), was $DELEG_WAS"
  fi
  [ "${KEEP:-0}" = 1 ] && { log "cleanup: KEEP=1, leaving $CLUSTER"; return; }
  if [ "$STORAGE" = nfs ]; then
    # The workers go first, while the server still answers: a worker removed after the server is gone keeps its exiting
    # processes waiting on the NFS client's goodbye to it, which a rehearsal saw last minutes and block the removal.
    for n in "$CLUSTER-worker" "$CLUSTER-worker2" "$CLUSTER-worker3"; do
      ko_rm_node "$CLUSTER" "$KO_MARK" "$n" >>"$LOG" 2>&1 || log "cleanup: removing $n failed or was refused"
    done
  fi
  local listed
  listed=$(kind get clusters 2>>"$LOG") || log "cleanup: kind get clusters failed"
  if grep -qx "$CLUSTER" <<<"$listed"; then
    ko_delete "$CLUSTER" "$KO_MARK" >>"$LOG" 2>&1 || log "cleanup: kind delete failed"
    listed=$(kind get clusters 2>>"$LOG")
    if grep -qx "$CLUSTER" <<<"$listed"; then log "cleanup: $CLUSTER STILL EXISTS"; else log "cleanup: deleted $CLUSTER"; fi
  else
    log "cleanup: $CLUSTER not listed (listed: $(tr '\n' ' ' <<<"$listed"))"
  fi
}
trap cleanup EXIT
# A setup failure voids the run; the scorer refuses a directory holding VOID.
die() {
  log "VOID: $*"
  echo "$*" >"$OUT/VOID"
  { k get pods -A -o wide; k get events -A --sort-by=.lastTimestamp | tail -60; } >>"$OUT/failure-state.txt" 2>&1
  exit 1
}
retry() {
  for _ in $(seq 1 40); do "$@" && return 0; sleep 3; done
  return 1
}

# A case name the script does not know, or one given twice, would otherwise run as nothing and be scored as absent.
# Each of node-lost, cut-writer and cut-writer-early takes a worker away for good, and three workers leave a world size
# of two only one node to lose, so a run holds at most one of them.
# The nfs-* cases need the NFS server and its claims, and the others read the hostPath directory from the host, so each
# storage runs its own cases and reference runs on either.
case "$STORAGE" in hostpath | nfs) ;; *) die "STORAGE='$STORAGE' is neither hostpath nor nfs" ;; esac
seen=" "
removing=0
for c in "${CASES[@]}"; do
  case "$STORAGE:$c" in
    *:reference | hostpath:rank-failed | hostpath:stale-workload | hostpath:deactivated) ;;
    hostpath:node-lost | hostpath:cut-writer | hostpath:cut-writer-early) removing=$((removing + 1)) ;;
    nfs:nfs-kill-before-fsync | nfs:nfs-kill-before-manifest | nfs:nfs-kill-before-latest | nfs:nfs-kill-after-latest) ;;
    nfs:nfs-corrupt-published | nfs:nfs-vis-efs | nfs:nfs-vis-long) ;;
    nfs:nfs-fallback-malformed | nfs:nfs-fallback-otherdir | nfs:nfs-fallback-unreadable) ;;
    nfs:nfs-rendezvous-late | nfs:nfs-rendezvous-never | nfs:nfs-rendezvous-never-unset) ;;
    *) die "case '$c' is unknown under STORAGE=$STORAGE" ;;
  esac
  case "$seen" in *" $c "*) die "case '$c' given twice" ;; esac
  seen="$seen$c "
done
[ "$removing" -le 1 ] || die "more than one of node-lost, cut-writer and cut-writer-early in one run"
# The scorer compares every restarted case with the reference of its own run.
case "$seen" in *" reference "*) ;; *" rank-failed "* | *" stale-workload "* | *" node-lost "* | *" cut-writer "* | *" cut-writer-early "* | *" nfs-"*)
  die "a restarted case needs reference in the same run" ;; esac

export PATH="$PWD/bin:$PATH"
command -v kustomize >/dev/null || make kustomize >>"$LOG" 2>&1 || die "make kustomize"
for tool in docker kind kubectl kustomize python3; do command -v "$tool" >/dev/null || die "missing tool $tool"; done
TRAIN_CTX=experiments/distributed-restart
if [ -n "$TRAINER_REV" ]; then
  TRAIN_CTX=$OUT/trainer-context
  mkdir -p "$TRAIN_CTX"
  cp experiments/distributed-restart/Dockerfile "$TRAIN_CTX/" || die "copying the Dockerfile"
  git show "$TRAINER_REV:experiments/distributed-restart/train.py" >"$TRAIN_CTX/train.py" 2>>"$LOG" ||
    die "no train.py at $TRAINER_REV"
  IMG=distributed-restart:rev-$(git rev-parse --short=8 "$TRAINER_REV")
fi
{
  echo "commit=$(git rev-parse HEAD)"
  # Every tracked file, since go.mod, the Dockerfiles and the Makefile feed the images as much as the sources do, and
  # untracked files only where a build would pick them up; this run's own evidence directory is untracked too.
  echo "dirty_files=$(($(git status --porcelain --untracked-files=no | wc -l) + $(git status --porcelain -- cmd internal api config experiments/distributed-restart | grep -c '^??')))"
  echo "kind=$(kind version)"
  echo "kueue=$KUEUE_VERSION"
  echo "cert_manager=$CERT_MANAGER_VERSION"
  # What the image carries, and what the tree holds; they differ only in a run made with TRAINER_REV.
  echo "train_py_sha256=$(sha256sum "$TRAIN_CTX/train.py" | cut -d' ' -f1)"
  echo "tree_train_py_sha256=$(sha256sum experiments/distributed-restart/train.py | cut -d' ' -f1)"
  echo "trainer_rev=${TRAINER_REV:-tree}"
  echo "rendezvous_timeout=$RDZV_TIMEOUT"
  echo "collective_timeout=$COLL_TIMEOUT"
  echo "late_join=$LATE_JOIN"
  echo "paid_budget=$PAID_BUDGET"
  echo "steps=$STEPS"
  echo "cases=${CASES[*]}"
  echo "storage=$STORAGE"
  if [ "$STORAGE" = nfs ]; then
    echo "nfs_server_image=$GANESHA_IMG"
    echo "nfs_efs_options=$EFS_OPTS"
    echo "nfs_long_options=$LONG_OPTS"
    echo "nfs_fresh_options=$FRESH_OPTS"
    echo "host_kernel=$(uname -r)"
  fi
} >"$OUT/provenance.txt"
log "provenance: $(tr '\n' ' ' <"$OUT/provenance.txt")"

log "== images"
docker build -q -t "$IMG" "$TRAIN_CTX" >>"$LOG" 2>&1 || die "image build"
echo "workload_image=$(docker image inspect "$IMG" --format '{{.Id}}')" >>"$OUT/provenance.txt"
make docker-build IMG=controller:$TAG >>"$LOG" 2>&1 || die "operator image"
make docker-build-gpu-simulator GPU_SIMULATOR_IMG=gpu-simulator:$TAG >>"$LOG" 2>&1 || die "simulator image"

log "== cluster $CLUSTER"
if [ "$STORAGE" = nfs ]; then
  cp hack/kind-config-restart-nfs.yaml "$OUT/kind-config.yaml"
else
  sed "s|SHARED_DIR|$SHARED|" hack/kind-config-restart.yaml >"$OUT/kind-config.yaml"
fi
ko_create "$CLUSTER" "$KO_MARK" --config "$OUT/kind-config.yaml" >>"$LOG" 2>&1 || die "kind create"
echo "node_image=$(docker inspect "$CLUSTER-worker" --format '{{.Config.Image}}')" >>"$OUT/provenance.txt"
for img in controller:$TAG gpu-simulator:$TAG "$IMG"; do
  kind load docker-image "$img" --name "$CLUSTER" >>"$LOG" 2>&1 || die "kind load $img"
done
k apply -f "https://github.com/cert-manager/cert-manager/releases/download/$CERT_MANAGER_VERSION/cert-manager.yaml" >>"$LOG" 2>&1 || die "cert-manager"
k -n cert-manager wait --for=condition=Available deploy --all --timeout=300s >>"$LOG" 2>&1 || die "cert-manager Available"
k apply --server-side -f "https://github.com/kubernetes-sigs/kueue/releases/download/$KUEUE_VERSION/manifests.yaml" >>"$LOG" 2>&1 || die "kueue"
k -n kueue-system wait --for=condition=Available deploy/kueue-controller-manager --timeout=300s >>"$LOG" 2>&1 || die "kueue Available"
kustomize build config/crd | k apply --server-side -f - >>"$LOG" 2>&1 || die "CRDs"
# shellcheck disable=SC2317  # called through retry
apply_operator() { kustomize build config/operator-webhook | k apply --server-side -f - >>"$LOG" 2>&1; }
retry apply_operator || die "operator"
OPDEP=$(k -n "$SYS" get deploy -o name | grep controller-manager | head -1)
[ -n "$OPDEP" ] || die "no controller-manager deployment"
k -n "$SYS" set image "$OPDEP" manager=controller:$TAG >>"$LOG" 2>&1 || die "operator image set"
k -n "$SYS" patch "$OPDEP" --type=json \
  -p '[{"op":"replace","path":"/spec/template/spec/containers/0/imagePullPolicy","value":"IfNotPresent"}]' >>"$LOG" 2>&1 ||
  die "operator pull policy"
k -n "$SYS" rollout status "$OPDEP" --timeout=240s >>"$LOG" 2>&1 || die "operator rollout"
kustomize build config/device-plugin | k apply -f - >>"$LOG" 2>&1 || die "device plugin"
k -n "$SYS" set image ds/gpu-simulator "*=gpu-simulator:$TAG" >>"$LOG" 2>&1 || die "simulator image set"
k -n "$SYS" patch ds/gpu-simulator --type=json \
  -p '[{"op":"add","path":"/spec/template/spec/containers/0/imagePullPolicy","value":"IfNotPresent"}]' >>"$LOG" 2>&1 ||
  die "simulator pull policy"
# One device per worker places the two ranks on two nodes by construction, and leaves two after one node is lost.
k -n "$SYS" set env ds/gpu-simulator FAKE_GPU_COUNT=1 >>"$LOG" 2>&1 || die "simulator count"
k -n "$SYS" rollout status ds/gpu-simulator --timeout=180s >>"$LOG" 2>&1 || die "simulator rollout"
gpus=""
for _ in $(seq 1 60); do
  gpus=$(k get nodes -l '!node-role.kubernetes.io/control-plane' -o jsonpath='{range .items[*]}{.status.allocatable.nvidia\.com/gpu}{" "}{end}')
  [ "$gpus" = "1 1 1 " ] && break
  sleep 3
done
[ "$gpus" = "1 1 1 " ] || die "workers do not each advertise one nvidia.com/gpu (allocatable: '$gpus')"

# The controllers run on the control-plane node, so freezing a worker can only take ranks with it.
# One rehearsal froze the worker the operator happened to run on, and nothing reconciled the job after that.
pin='{"spec":{"template":{"spec":{"nodeSelector":{"node-role.kubernetes.io/control-plane":""},
  "tolerations":[{"key":"node-role.kubernetes.io/control-plane","operator":"Exists","effect":"NoSchedule"}]}}}}'
for dep in "$SYS/${OPDEP#*/}" kueue-system/kueue-controller-manager cert-manager/cert-manager \
  cert-manager/cert-manager-webhook cert-manager/cert-manager-cainjector kube-system/coredns; do
  # Retried: Kueue's webhook mutates Deployments and refuses connections for a while after its own rollout.
  retry k -n "${dep%%/*}" patch deploy "${dep#*/}" --type=strategic -p "$pin" >>"$LOG" 2>&1 || die "pin $dep"
  k -n "${dep%%/*}" rollout status deploy "${dep#*/}" --timeout=240s >>"$LOG" 2>&1 || die "rollout of pinned $dep"
done
k get pods -A -o wide >"$OUT/placement.txt" 2>>"$LOG"
for ns in "$SYS" kueue-system cert-manager kube-system; do
  off=$(k -n "$ns" get pods -o jsonpath='{range .items[?(@.metadata.ownerReferences[0].kind=="ReplicaSet")]}{.spec.nodeName}{"\n"}{end}' |
    grep -v "^$CLUSTER-control-plane$" | grep -c .)
  [ "$off" = 0 ] || die "$off controller Pod(s) in $ns run off the control plane (see placement.txt)"
done

NFS_IP=""
if [ "$STORAGE" = nfs ]; then
  log "== nfs server"
  # Kernel 7.0's NFS client asks for directory delegations, ganesha 4.0.8 answers that operation with NFS4ERR_OP_ILLEGAL,
  # and the client then fails directory reads with EREMOTEIO, which a rank would report as a crash of its own.
  # Turning the client's request off gives it no directory delegations, which is also what it has against a server that
  # grants none; the parameter is the host kernel's, so it is recorded here and put back on exit.
  # Loaded only when absent: modprobe needs the running kernel's module files inside the node even for a loaded module.
  [ -d /sys/module/nfsv4 ] || docker exec "$CLUSTER-control-plane" sh -c "modprobe nfsv4" >>"$LOG" 2>&1 || die "loading nfsv4"
  # A kernel whose client never asks for directory delegations has no such parameter, and nothing to turn off.
  if [ -e "$DELEG" ]; then
    DELEG_WAS=$(cat "$DELEG" 2>>"$LOG") || die "reading $DELEG"
    set_deleg N >>"$LOG" 2>&1 || die "setting $DELEG"
    [ "$(cat "$DELEG")" = N ] || die "$DELEG is not N after setting it"
  fi
  echo "directory_delegations_was=${DELEG_WAS:-absent}" >>"$OUT/provenance.txt"
  echo "directory_delegations_run=$(cat "$DELEG" 2>>"$LOG" || echo absent)" >>"$OUT/provenance.txt"
  # shellcheck disable=SC2317  # called through retry
  apply_nfs() {
    cat <<EOF | k apply -f - >>"$LOG" 2>&1
apiVersion: v1
kind: Namespace
metadata:
  name: nfs
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: ganesha
  namespace: nfs
data:
  ganesha.conf: |
    NFS_CORE_PARAM {
      Protocols = 4;
      NFS_Port = 2049;
      Enable_NLM = false;
      Enable_RQUOTA = false;
    }
    NFSV4 {
      # Without a grace period a restarted server serves at once; no case restarts it.
      Graceless = true;
      Minor_Versions = 1, 2;
      # The ranks write as root and the scorer reads owners nowhere, so ids pass as numbers and need no idmapd.
      Allow_Numeric_Owners = true;
      Only_Numeric_Owners = true;
      Delegations = false;
      RecoveryRoot = /var/lib/nfs/ganesha;
    }
    EXPORT {
      Export_Id = 1;
      Path = /export;
      Pseudo = /;
      Access_Type = RW;
      Squash = No_Root_Squash;
      Protocols = 4;
      Transports = TCP;
      SecType = sys;
      FSAL { Name = VFS; }
    }
    LOG { Default_Log_Level = EVENT; }
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: ganesha
  namespace: nfs
spec:
  replicas: 1
  strategy:
    type: Recreate
  selector:
    matchLabels: {app: ganesha}
  template:
    metadata:
      labels: {app: ganesha}
    spec:
      # On the control plane with the controllers, so no case that takes a worker takes the server.
      nodeSelector: {node-role.kubernetes.io/control-plane: ""}
      tolerations:
        - {key: node-role.kubernetes.io/control-plane, operator: Exists, effect: NoSchedule}
      containers:
        - name: ganesha
          image: $GANESHA_IMG
          command: ["sh", "-c", "mkdir -p /usr/local/var/run/ganesha /var/lib/nfs/ganesha && exec ganesha.nfsd -F -L /dev/stdout -f /etc/ganesha/ganesha.conf -p /usr/local/var/run/ganesha/ganesha.pid"]
          securityContext: {privileged: true}
          ports: [{containerPort: 2049}]
          volumeMounts:
            - {name: export, mountPath: /export}
            - {name: config, mountPath: /etc/ganesha}
            - {name: state, mountPath: /var/lib/nfs/ganesha}
      volumes:
        - name: export
          hostPath: {path: $EXPORT, type: DirectoryOrCreate}
        - name: config
          configMap: {name: ganesha}
        - name: state
          emptyDir: {}
---
apiVersion: v1
kind: Service
metadata:
  name: ganesha
  namespace: nfs
spec:
  selector: {app: ganesha}
  ports: [{name: nfs, port: 2049}]
EOF
  }
  retry apply_nfs || die "nfs server"
  k -n nfs rollout status deploy/ganesha --timeout=240s >>"$LOG" 2>&1 || die "nfs server rollout"
  # The kubelet mounts from the node's own network namespace, which resolves no cluster names, so the PV names the address.
  NFS_IP=$(k -n nfs get svc ganesha -o jsonpath='{.spec.clusterIP}' 2>>"$LOG")
  [ -n "$NFS_IP" ] || die "no ClusterIP for the nfs server"
  echo "nfs_server=$NFS_IP" >>"$OUT/provenance.txt"
  # A mount from a worker's root namespace, as the kubelet will make it, before any case depends on one.
  # shellcheck disable=SC2317  # called through retry
  try_mount() {
    docker exec "$CLUSTER-worker" sh -c "mkdir -p /mnt/nfscheck && mount -t nfs -o $(tr ' ' , <<<"$EFS_OPTS") $NFS_IP:/ /mnt/nfscheck &&
      ls /mnt/nfscheck && umount /mnt/nfscheck" >>"$LOG" 2>&1
  }
  retry try_mount || die "a worker cannot mount $NFS_IP:/"
fi

# volumes_yaml prints the claims the ranks mount: in hostpath mode one claim on the host directory every worker binds, and
# in nfs mode three on the NFS server: shared with the EFS options, shared-long with the provocation's, and shared-fresh,
# with no cache, for the probers' discovery.
volumes_yaml() {
  if [ "$STORAGE" = hostpath ]; then
    cat <<EOF
---
apiVersion: v1
kind: PersistentVolume
metadata:
  name: rst-shared
spec:
  capacity:
    storage: 1Gi
  accessModes: ["ReadWriteMany"]
  storageClassName: ""
  hostPath:
    path: /shared
    type: Directory
  claimRef:
    namespace: $NS
    name: shared
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: shared
  namespace: $NS
spec:
  accessModes: ["ReadWriteMany"]
  storageClassName: ""
  volumeName: rst-shared
  resources:
    requests:
      storage: 1Gi
EOF
    return
  fi
  local claim opts o
  for claim in shared shared-long shared-fresh; do
    opts=$EFS_OPTS
    [ "$claim" = shared-long ] && opts=$LONG_OPTS
    [ "$claim" = shared-fresh ] && opts=$FRESH_OPTS
    cat <<EOF
---
apiVersion: v1
kind: PersistentVolume
metadata:
  name: rstnfs-$claim
spec:
  capacity:
    storage: 1Gi
  accessModes: ["ReadWriteMany"]
  storageClassName: ""
  mountOptions:
EOF
    for o in $opts; do echo "    - $o"; done
    cat <<EOF
  nfs:
    server: $NFS_IP
    path: /
  claimRef:
    namespace: $NS
    name: $claim
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: $claim
  namespace: $NS
spec:
  accessModes: ["ReadWriteMany"]
  storageClassName: ""
  volumeName: rstnfs-$claim
  resources:
    requests:
      storage: 1Gi
EOF
  done
}

log "== queue and shared volume"
k apply -f config/kueue/resourceflavor.yaml >>"$LOG" 2>&1 || die "resource flavor"
# shellcheck disable=SC2317  # called through retry
apply_setup() {
  cat <<EOF | k apply -f - >>"$LOG" 2>&1
apiVersion: v1
kind: Namespace
metadata:
  name: $NS
---
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata:
  name: $NS-quota
spec:
  tenant: $NS
  targetNamespace: $NS
  limits:
    gpuCount: 2
  trainingQuota: true
$(volumes_yaml)
EOF
}
retry apply_setup || die "queue and volume"
lq=""
for _ in $(seq 1 60); do
  lq=$(k -n "$NS" get localqueue "gpu-$NS" -o name 2>>"$LOG")
  bound=$(k -n "$NS" get pvc shared -o jsonpath='{.status.phase}')
  [ "$STORAGE" = nfs ] && [ "$bound" = Bound ] && bound=$(k -n "$NS" get pvc shared-long -o jsonpath='{.status.phase}')
  [ "$STORAGE" = nfs ] && [ "$bound" = Bound ] && bound=$(k -n "$NS" get pvc shared-fresh -o jsonpath='{.status.phase}')
  [ -n "$lq" ] && [ "$bound" = Bound ] && break
  sleep 3
done
[ -n "$lq" ] && [ "$bound" = Bound ] || die "no LocalQueue gpu-$NS or claim not Bound (lq='$lq' pvc='$bound')"

# sample appends one line of what the case is waiting on: the MLTrainingJob's status, every Job and Workload of the
# namespace with the attempt each belongs to, and the Nodes.
# A read that fails is named in the sample's errors, so an empty list it stands in for is never read as "none existed".
# The optional third and fourth arguments let a background sampler write its own file through its own scratch files.
sample() {
  local name=$1 dir=$2 out=${3:-timeline.jsonl} tag=${4:-fg} started errors=""
  started=$(now)
  k -n "$NS" get mltrainingjob "$name" -o json >"$dir/.$tag.mltj.json" 2>>"$LOG" || { echo null >"$dir/.$tag.mltj.json"; errors="$errors mltj"; }
  k -n "$NS" get jobs -o json >"$dir/.$tag.jobs.json" 2>>"$LOG" || { echo '{"items":[]}' >"$dir/.$tag.jobs.json"; errors="$errors jobs"; }
  k -n "$NS" get workloads -o json >"$dir/.$tag.wls.json" 2>>"$LOG" || { echo '{"items":[]}' >"$dir/.$tag.wls.json"; errors="$errors workloads"; }
  k get nodes -o json >"$dir/.$tag.nodes.json" 2>>"$LOG" || { echo '{"items":[]}' >"$dir/.$tag.nodes.json"; errors="$errors nodes"; }
  python3 - "$(now)" "$dir" "$tag" "$started" "$errors" >>"$dir/$out" <<'PY'
import json, sys
d, tag = sys.argv[2], sys.argv[3]
load = lambda f: json.load(open(f"{d}/.{tag}.{f}"))
mltj, jobs, wls, nodes = load("mltj.json"), load("jobs.json"), load("wls.json"), load("nodes.json")
attempt = "platform.lkhun9311.github.io/mltrainingjob-attempt"
ready = lambda n: next((c["status"] for c in n["status"].get("conditions", []) if c["type"] == "Ready"), None)
print(json.dumps({
    "observed": sys.argv[1],
    "started": sys.argv[4],
    "errors": sys.argv[5].split(),
    "status": (mltj or {}).get("status"),
    "annotations": ((mltj or {}).get("metadata") or {}).get("annotations"),
    "jobs": [{"name": j["metadata"]["name"], "uid": j["metadata"]["uid"], "attempt": j["metadata"].get("labels", {}).get(attempt),
              "created": j["metadata"].get("creationTimestamp"),
              "deleting": "deletionTimestamp" in j["metadata"], "suspend": j["spec"].get("suspend"),
              "conditions": [f"{c['type']}:{c.get('reason')}" for c in (j.get("status") or {}).get("conditions", [])
                             if c.get("status") == "True"],
              "active": (j.get("status") or {}).get("active", 0)} for j in jobs["items"]],
    "workloads": [{"name": w["metadata"]["name"], "uid": w["metadata"]["uid"], "finalizers": w["metadata"].get("finalizers"),
                   "deleting": "deletionTimestamp" in w["metadata"], "active": w["spec"].get("active", True)}
                  for w in wls["items"]],
    "nodes": {n["metadata"]["name"]: ready(n) for n in nodes["items"]},
}, sort_keys=True))
PY
}

# field prints one value of the MLTrainingJob's status computed by a Python expression over `s`, or nothing.
field() {
  k -n "$NS" get mltrainingjob "$1" -o json 2>>"$LOG" | python3 -c "
import json,sys
try:
    s=json.load(sys.stdin).get('status') or {}
    a=s.get('attempts') or []
    v=$2
    print('' if v is None else v)
except Exception as e:
    print('', end='')"
}

# wait_for samples once a second until the expression is truthy or the budget is spent; it never dies, so a case
# that does not reach a state is scored as such rather than voiding the run.
wait_for() {
  local name=$1 dir=$2 expr=$3 budget=$4 t0=$SECONDS v
  while ((SECONDS - t0 < budget)); do
    sample "$name" "$dir"
    v=$(field "$name" "$expr")
    [ -n "$v" ] && [ "$v" != False ] && return 0
    sleep 1
  done
  log "  timed out after $budget s waiting for: $expr"
  return 1
}

# hold samples for the given seconds; the scorer checks what each sample of the window shows.
hold() {
  local name=$1 dir=$2 seconds=$3 t0=$SECONDS
  while ((SECONDS - t0 < seconds)); do sample "$name" "$dir"; sleep 1; done
}

# wait_steps waits until the ranks' own records show n steps: Ready Pods are not yet training, and a fault injected
# between the two would test a job that had not started.
wait_steps() { wait_events "$1" "$2" step "$3"; }

# wait_events waits until the ranks' own records show n records of one event.
wait_events() {
  local name=$1 dir=$2 event=$3 n=$4 t0=$SECONDS got
  while ((SECONDS - t0 < 180)); do
    sample "$name" "$dir"
    got=$(cat "$dir"/log-*.txt 2>>"$LOG" | grep -c "\"event\": \"$event\"")
    [ "${got:-0}" -ge "$n" ] && return 0
    sleep 1
  done
  log "  timed out after 180 s waiting for $n $event records"
  return 1
}

mark() { echo "{\"at\": \"$(now)\", \"mark\": \"$2\"}" >>"$1/marks.jsonl"; }

# vol runs a shell command in the volume's root as the storage itself holds it: the host side of the bind mount, or the
# NFS server's export directory on the control-plane node, read below the server and so through no client's cache.
vol() {
  if [ "$STORAGE" = nfs ]; then
    docker exec "$CLUSTER-control-plane" sh -c "cd $EXPORT && $1"
  else
    (cd "$SHARED" && sh -c "$1")
  fi
}

# listing prints every file and directory of a job's tree on the shared volume as "<mtime> <size> <path>", read where vol
# reads, so it needs no worker and no API server.
listing() { vol "find '$1' -printf '%T@ %s %p\n' | sort -k3" 2>>"$LOG"; }

# snapshot records, from the storage side, what a restarted attempt will find: every path with its size, what LATEST
# names, every MANIFEST, and the sha256 of every shard and temporary shard file.
snapshot() {
  local name=$1 dir=$2 tag=$3
  listing "$name" >"$dir/listing-$tag.txt"
  vol "cat '$name/LATEST'" >"$dir/latest-$tag.txt" 2>>"$LOG" || log "  no LATEST in the $tag snapshot"
  vol "for m in '$name'/a*/*/MANIFEST; do [ -e \"\$m\" ] && { echo \"\$m\"; cat \"\$m\"; echo; }; done" >"$dir/manifests-$tag.txt" 2>>"$LOG"
  vol "find '$name' -type f -name 'rank-*.pt*' -exec sha256sum {} +" >"$dir/shards-$tag.txt" 2>>"$LOG"
}

# The background sampler keeps sampling while the foreground acts, so no stretch of a case goes unobserved between the
# actions it takes; it writes its own file, which the scorer merges with the foreground's.
SAMPLER=""
start_sampler() {
  local name=$1 dir=$2
  # shellcheck disable=SC2317  # the trap runs in the background subshell
  (trap 'exit 0' TERM; while :; do sample "$name" "$dir" timeline-bg.jsonl bg; sleep 0.5; done) &
  SAMPLER=$!
}
stop_sampler() {
  [ -n "$SAMPLER" ] || return 0
  kill "$SAMPLER" 2>>"$LOG"
  wait "$SAMPLER" 2>>"$LOG"
  SAMPLER=""
}

collect_pods() {
  local name=$1 dir=$2 started=" "
  # shellcheck disable=SC2046  # word splitting of the pid list is intended
  trap 'kill $(jobs -p) 2>>"$LOG"; exit 0' TERM
  while :; do
    k -n "$NS" get pods -l "platform.lkhun9311.github.io/mltrainingjob=$name" -o json >"$dir/.pods.json" 2>>"$LOG" || { sleep 1; continue; }
    for pair in $(python3 -c 'import json,sys
for p in json.load(open(sys.argv[1]))["items"]:
    cs=(p.get("status",{}).get("containerStatuses") or [{}])[0]
    if cs.get("state",{}).get("running") or cs.get("state",{}).get("terminated"):
        m=p["metadata"]
        print(":".join([m["name"], m["uid"], p["spec"].get("nodeName") or "",
                        m.get("labels",{}).get("platform.lkhun9311.github.io/mltrainingjob-attempt",""),
                        m.get("annotations",{}).get("batch.kubernetes.io/job-completion-index","")]))' "$dir/.pods.json"); do
      case "$started" in *" $pair "*) continue ;; esac
      started="$started$pair "
      IFS=: read -r pod uid node attempt index <<<"$pair"
      # The attempt and the rank bind a Pod, and the node it ran on, to the records its rank writes.
      echo "{\"pod\": \"$pod\", \"uid\": \"$uid\", \"node\": \"$node\", \"attempt\": \"$attempt\", \"rank\": \"$index\"}" >>"$dir/pods.jsonl"
      k -n "$NS" logs -f "$pod" >"$dir/log-$uid.txt" 2>>"$LOG" &
    done
    # How each rank's container ended, once: a kill fault's record is written before the kill, so only the exit code
    # shows that the signal, and not some other exit, ended the rank.
    python3 - "$dir/.pods.json" "$dir/exits.jsonl" <<'PY' 2>>"$LOG"
import json, os, sys
seen = {json.loads(l)["uid"] for l in open(sys.argv[2])} if os.path.exists(sys.argv[2]) else set()
with open(sys.argv[2], "a") as out:
    for p in json.load(open(sys.argv[1]))["items"]:
        t = ((p.get("status", {}).get("containerStatuses") or [{}])[0].get("state") or {}).get("terminated")
        if t and p["metadata"]["uid"] not in seen:
            out.write(json.dumps({"uid": p["metadata"]["uid"], "pod": p["metadata"]["name"], "exit": t.get("exitCode"),
                                  "reason": t.get("reason"), "started": t.get("startedAt"),
                                  "finished": t.get("finishedAt")}) + "\n")
PY
    sleep 1
  done
}

submit() {
  local name=$1 dir=$2 env=$3 claim=${4:-shared}
  cat <<EOF >"$dir/mltrainingjob.yaml"
apiVersion: platform.lkhun9311.github.io/v1
kind: MLTrainingJob
metadata:
  name: $name
  namespace: $NS
spec:
  queue: gpu-$NS
  image: $IMG
  gpuCount: 1
  distributed:
    worldSize: 2
    maxRestarts: 1
  stateVolume:
    claimName: $claim
    mountPath: /shared
  command:
    - sh
    - -c
    - |
      export CKPT_RUN_ID=$name CKPT_DIR=/shared CKPT_JOB_ID=$name CKPT_STEPS=$STEPS CKPT_STEP_SLEEP=1 OMP_NUM_THREADS=1 $env
      python /work/train.py
EOF
  # python is started without exec: as the container's PID 1 it cannot SIGKILL itself, an injected kill is a no-op,
  # and the rank trains on. The first rehearsal ran it with exec, and its killed ranks finished their jobs on attempt 1.
  k apply -f "$dir/mltrainingjob.yaml" >>"$LOG" 2>&1 || { log "  create refused"; echo "create refused" >"$dir/VOID"; return 1; }
  collect_pods "$name" "$dir" &
  COLLECTORS+=($!)
}

finish() {
  local name=$1 dir=$2
  sleep 5
  kill "${COLLECTORS[-1]}" 2>>"$LOG"
  wait "${COLLECTORS[-1]}" 2>>"$LOG"
  stop_sampler
  k -n "$NS" get mltrainingjob "$name" -o json >"$dir/final-mltj.json" 2>>"$LOG"
  k -n "$NS" get job "$name" -o json >"$dir/final-job.json" 2>>"$LOG"
  # Read where the storage holds it, so a node a case killed is not needed for it.
  vol "find '$name' -type f | sort" >"$dir/shared-files.txt" 2>>"$LOG"
  listing "$name" >"$dir/listing-final.txt"
  if [ "$STORAGE" = nfs ]; then
    snapshot "$name" "$dir" final
    nfs_case_end "$dir"
  elif compgen -G "$SHARED/$name/a*/heartbeat-rank-*.jsonl" >/dev/null; then
    mkdir -p "$dir/volume"
    for f in "$SHARED/$name"/a*/heartbeat-rank-*.jsonl; do
      cp "$f" "$dir/volume/$(basename "$(dirname "$f")")-$(basename "$f")" 2>>"$LOG" || log "  copying $f failed"
    done
  fi
  echo "$name" >"$dir/name"
  log "  phase '$(field "$name" "s.get('phase')")', attempts $(field "$name" "len(a)")"
  k -n "$NS" delete mltrainingjob "$name" --wait=true --timeout=120s >>"$LOG" 2>&1 || log "  delete of $name did not finish"
}

# void_case ends a case whose fault could not be injected: its evidence would show a job that was never faulted.
void_case() {
  local name=$1 dir=$2
  shift 2
  log "  VOID case: $*"
  echo "$*" >"$dir/VOID"
  kill "${COLLECTORS[-1]}" 2>>"$LOG"
  stop_sampler
  k -n "$NS" delete mltrainingjob "$name" --wait=true --timeout=120s >>"$LOG" 2>&1 || log "  delete of $name did not finish"
}

workload_of() { field "$1" "a[0].get('workloadName')"; }

# hold_workload appends the test's finalizer to a Workload; set as a whole list it would remove Kueue's own
# kueue.x-k8s.io/resource-in-use, which the stale-workload runs up to 2026-11-01 did.
hold_workload() {
  k -n "$NS" patch workload "$1" --type=json -p '[{"op":"add","path":"/metadata/finalizers/-","value":"rst.test/hold"}]' >>"$LOG" 2>&1
}

# release_workload removes only the test's finalizer, by its index, with a test op that fails the patch if the index no
# longer holds it.
release_workload() {
  local i
  i=$(k -n "$NS" get workload "$1" -o json 2>>"$LOG" |
    python3 -c 'import json,sys; print(json.load(sys.stdin)["metadata"]["finalizers"].index("rst.test/hold"))' 2>>"$LOG") || return 1
  k -n "$NS" patch workload "$1" --type=json \
    -p "[{\"op\":\"test\",\"path\":\"/metadata/finalizers/$i\",\"value\":\"rst.test/hold\"},{\"op\":\"remove\",\"path\":\"/metadata/finalizers/$i\"}]" >>"$LOG" 2>&1
}
rank_node() {
  k -n "$NS" get pods -l "platform.lkhun9311.github.io/mltrainingjob=$1" \
    -o jsonpath="{range .items[?(@.metadata.annotations.batch\.kubernetes\.io/job-completion-index==\"$2\")]}{.spec.nodeName}{end}"
}

# fence writes the acknowledgement that the victim is off, with a mark on each side of the write.
fence() {
  local name=$1 dir=$2 victim=$3
  mark "$dir" "fence-start $victim"
  k -n "$NS" annotate --overwrite mltrainingjob "$name" "platform.lkhun9311.github.io/fenced-nodes=$victim" >>"$LOG" 2>&1 ||
    { void_case "$name" "$dir" "annotating the fence failed"; return 2; }
  mark "$dir" "fenced $victim"
}

# cut_writer runs cut-writer, or its negative control cut-writer-early, from the point where both ranks are training.
# Rank 1's node loses the API server and keeps its rank, which goes on writing to the shared volume; the Node is then
# deleted, and the next attempt must wait for the fencing acknowledgement.
# In cut-writer the machine is stopped and seen to have stopped writing before the acknowledgement is written.
# In cut-writer-early the acknowledgement comes first, as an operator who trusted it too soon would write it, and the
# machine is stopped only after attempt 2 has been writing for 20 s.
cut_writer() {
  local case=$1 name=$2 dir=$3 victim cp4 cp6 fam ipt ip ready t0 prev cur same
  victim=$(rank_node "$name" 1)
  [ -n "$victim" ] || { void_case "$name" "$dir" "no node for rank 1"; return 2; }
  docker inspect "$victim" --format '{{.Id}}' >"$dir/victim-id.txt" 2>>"$LOG" || { void_case "$name" "$dir" "no container $victim"; return 2; }
  cp4=$(docker inspect "$CLUSTER-control-plane" --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' 2>>"$LOG")
  cp6=$(docker inspect "$CLUSTER-control-plane" --format '{{range .NetworkSettings.Networks}}{{.GlobalIPv6Address}}{{end}}' 2>>"$LOG")
  [ -n "$cp4" ] || { void_case "$name" "$dir" "no IPv4 address for $CLUSTER-control-plane"; return 2; }
  echo "victim=$victim control_plane_ipv4=$cp4 control_plane_ipv6=$cp6" >"$dir/cut.txt"

  mark "$dir" "cut-start $victim"
  # The kubelet, kube-proxy and kindnet run in the node's root namespace and reach the API server at the control plane's
  # address; Pods reach it through the Service, whose DNAT leaves that address for FORWARD; and the API server reaches the
  # kubelet on 10250 for logs and exec.
  # The inbound half of connections already open is dropped too: a receiver takes data whose ACKs never leave, so a watch
  # the kubelet already holds could otherwise still hear of its Pod's deletion and stop the rank this case keeps running.
  # Pod-to-Pod traffic, gloo's and DNS's, is addressed to Pods and is not matched, and the volume is a bind mount.
  for fam in 4 6; do
    ipt=iptables ip=$cp4
    [ "$fam" = 6 ] && { ipt=ip6tables ip=$cp6; }
    [ -n "$ip" ] || continue
    { docker exec "$victim" "$ipt" -I OUTPUT 1 -d "$ip" -p tcp --dport 6443 -j DROP &&
      docker exec "$victim" "$ipt" -I INPUT 1 -s "$ip" -p tcp --sport 6443 -j DROP &&
      docker exec "$victim" "$ipt" -I FORWARD 1 -d "$ip" -p tcp --dport 6443 -j DROP &&
      docker exec "$victim" "$ipt" -I INPUT 1 -s "$ip" -p tcp --dport 10250 -j DROP; } >>"$LOG" 2>&1 ||
      { void_case "$name" "$dir" "inserting the IPv$fam rules on $victim failed"; return 2; }
  done
  mark "$dir" "cut $victim"
  { docker exec "$victim" iptables -S; docker exec "$victim" ip6tables -S; } >"$dir/cut-rules.txt" 2>&1 ||
    { void_case "$name" "$dir" "listing the rules on $victim failed"; return 2; }

  # The kubelet can no longer renew its lease, so the node lifecycle controller marks the Node not Ready.
  t0=$SECONDS ready=True
  while ((SECONDS - t0 < 180)); do
    ready=$(k get node "$victim" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>>"$LOG") || ready=read-failed
    { [ "$ready" = Unknown ] || [ "$ready" = False ]; } && break
    sleep 1
  done
  { [ "$ready" = Unknown ] || [ "$ready" = False ]; } || { log "  $victim not seen not Ready 180 s after the cut (last '$ready')"; return 1; }
  # One more sample before the deletion, so the timeline the scorer reads holds the not-Ready Node and not only this loop.
  sample "$name" "$dir"
  mark "$dir" "notready $victim $ready"

  mark "$dir" "node-delete-start $victim"
  k delete node "$victim" --wait=false >>"$LOG" 2>&1 || { void_case "$name" "$dir" "deleting node $victim failed"; return 2; }
  mark "$dir" "node-deleted $victim"
  # Pod garbage collection removes the Pods of a Node that no longer exists; then only the fencing remains.
  # A controller that let the deleted Node count as fenced would start attempt 2 instead, and the wait ends on that too,
  # so the scorer sees a premature attempt rather than a timeout.
  wait_for "$name" "$dir" "'to be fenced' in (a[0].get('waitingFor') or '') or len(a) > 1" 300 || return 1
  mark "$dir" "fence-hold-start"
  listing "$name" >"$dir/listing-hold-start.txt"
  hold "$name" "$dir" 10
  # Neither an unrelated annotation nor a fence naming another node may release the barrier.
  k -n "$NS" annotate --overwrite mltrainingjob "$name" rst.test/poke=1 \
    "platform.lkhun9311.github.io/fenced-nodes=$CLUSTER-no-such-node" >>"$LOG" 2>&1 ||
    { void_case "$name" "$dir" "the decoy annotations failed"; return 2; }
  mark "$dir" "decoy-annotated"
  hold "$name" "$dir" 20
  listing "$name" >"$dir/listing-hold-end.txt"
  mark "$dir" "fence-hold-end"
  # Read now: the kill takes the node's network namespace, and these counters, with it.
  { docker exec "$victim" iptables -L -v -n -x; docker exec "$victim" ip6tables -L -v -n -x; } >"$dir/cut-counters.txt" 2>&1 ||
    { void_case "$name" "$dir" "reading the counters on $victim failed"; return 2; }

  if [ "$case" = cut-writer-early ]; then
    fence "$name" "$dir" "$victim" || return 2
    t0=$SECONDS
    while ((SECONDS - t0 < 300)) && [ ! -s "$SHARED/$name/a2/heartbeat-rank-0.jsonl" ]; do sample "$name" "$dir"; sleep 1; done
    [ -s "$SHARED/$name/a2/heartbeat-rank-0.jsonl" ] || { log "  attempt 2 wrote nothing 300 s after the early fence"; return 1; }
    mark "$dir" "a2-writing"
    hold "$name" "$dir" 20
    mark "$dir" "overlap-hold-end"
  fi

  # Power off: SIGKILL to the node's init ends every process in it, the lingering rank among them.
  mark "$dir" "kill-start $victim"
  docker kill "$victim" >>"$LOG" 2>&1 || { void_case "$name" "$dir" "killing $victim failed"; return 2; }
  mark "$dir" "killed $victim"
  docker inspect "$victim" --format '{{json .State}}' >"$dir/victim-state.json" 2>>"$LOG" ||
    { void_case "$name" "$dir" "inspecting $victim after the kill failed"; return 2; }

  if [ "$case" = cut-writer ]; then
    # The acknowledgement is written only once nothing under a1/ has changed for five consecutive looks.
    t0=$SECONDS prev="" same=0
    while ((SECONDS - t0 < 90)); do
      sample "$name" "$dir"
      cur=$(listing "$name" | grep " $name/a1/")
      if [ "$cur" = "$prev" ]; then same=$((same + 1)); else same=0; fi
      prev=$cur
      [ "$same" -ge 5 ] && break
      sleep 1
    done
    [ "$same" -ge 5 ] || { log "  attempt 1's files still changing 90 s after the kill"; return 1; }
    listing "$name" >"$dir/listing-prefence.txt"
    fence "$name" "$dir" "$victim" || return 2
  fi
  wait_for "$name" "$dir" "s.get('phase') == 'Succeeded' and len(a) == 2" "$CASE_BUDGET"
}

WORKERS=("$CLUSTER-worker" "$CLUSTER-worker2" "$CLUSTER-worker3")

# helper_pod starts one nfs_probe.py Pod on a node, with the job's claim at /watch and the uncached claim at /list.
helper_pod() {
  local pod=$1 node=$2 claim=$3 mode=$4 job=$5 other=shared-fresh
  k -n "$NS" create configmap nfs-probe --from-file=experiments/distributed-restart/nfs_probe.py --dry-run=client -o yaml |
    k apply -f - >>"$LOG" 2>&1 || return 1
  cat <<EOF | k apply -f - >>"$LOG" 2>&1
apiVersion: v1
kind: Pod
metadata:
  name: $pod
  namespace: $NS
  labels: {rst.test/helper: "$job"}
spec:
  # Placed by name: a cordoned node still runs it, and no scheduler decides where the cache it poisons lives.
  nodeName: $node
  restartPolicy: Never
  terminationGracePeriodSeconds: 1
  containers:
    - name: probe
      image: $IMG
      command: ["python", "/probe/nfs_probe.py", "$mode", "$job"]
      env:
        - {name: NODE_NAME, value: $node}
      volumeMounts:
        - {name: watch, mountPath: /watch}
        - {name: list, mountPath: /list}
        - {name: probe, mountPath: /probe}
  volumes:
    - name: watch
      persistentVolumeClaim: {claimName: $claim}
    - name: list
      persistentVolumeClaim: {claimName: $other}
    - name: probe
      configMap: {name: nfs-probe}
EOF
}

# a1_node prints the node attempt 1's rank ran on, from the Pods the collector recorded.
a1_node() {
  python3 -c 'import json,sys
for l in open(sys.argv[1]):
    p=json.loads(l)
    if p["attempt"]=="1" and p["rank"]==sys.argv[2]:
        print(p["node"]); break' "$1/pods.jsonl" "$2" 2>>"$LOG"
}

# nfs_case_end keeps every helper Pod's records and removes the Pods, and uncordons every worker, so the next case starts
# from three schedulable nodes.
nfs_case_end() {
  local dir=$1 p
  for p in $(k -n "$NS" get pods -l rst.test/helper -o name 2>>"$LOG"); do
    k -n "$NS" logs "$p" >"$dir/helper-${p#pod/}.txt" 2>>"$LOG" || log "  logs of $p failed"
  done
  k -n "$NS" delete pods -l rst.test/helper --wait=true --timeout=60s >>"$LOG" 2>&1 || log "  deleting helper Pods failed"
  for p in "${WORKERS[@]}"; do k uncordon "$p" >>"$LOG" 2>&1 || log "  uncordon $p failed"; done
}

# nfs_restart runs a restart case on the NFS claims.
# Attempt 1's Workload is held by a finalizer from admission, so attempt 2 cannot start until attempt 1's Pods are gone,
# the storage has been read as attempt 2 will find it, and the case's between-attempt action is done and recorded.
# Cordoning a node makes attempt 2 run on the other two, so a shard is read back by a client other than its writer.
nfs_restart() {
  local case=$1 name=$2 dir=$3 claim=$4 env=$5 cordon=$6 helpers=$7 wl t0 left node idle n
  # Helpers on every worker hold the claim mounted from before attempt 1 starts, so each node's client cache of it,
  # which the kubelet would drop with its last mount, lives on from attempt 1 into attempt 2.
  if [ "$helpers" != none ]; then
    for n in "${WORKERS[@]}"; do
      helper_pod "$helpers-${n##*-}" "$n" "$claim" "$helpers" "$name" || { void_case "$name" "$dir" "$helpers helper on $n not created"; return 2; }
    done
    for n in "${WORKERS[@]}"; do
      k -n "$NS" wait --for=condition=Ready "pod/$helpers-${n##*-}" --timeout=120s >>"$LOG" 2>&1 ||
        { void_case "$name" "$dir" "$helpers helper on $n not Ready"; return 2; }
    done
    mark "$dir" "helpers-ready $helpers"
  fi
  submit "$name" "$dir" "$env" "$claim" || return 2
  start_sampler "$name" "$dir"
  wait_for "$name" "$dir" "a[0].get('workloadName') if a else None" 120 || return 1
  wl=$(workload_of "$name")
  hold_workload "$wl" || { void_case "$name" "$dir" "finalizer patch on $wl failed"; return 2; }
  mark "$dir" "finalizer-added $wl"
  wait_events "$name" "$dir" fault 1 || return 1
  mark "$dir" "fault-seen"
  wait_for "$name" "$dir" "a[0].get('state') == 'Stopping'" 180 || return 1
  # The surviving rank fails its next collective and exits; until then it is a writer, and the snapshot would race it.
  t0=$SECONDS left=x
  while ((SECONDS - t0 < 180)); do
    sample "$name" "$dir"
    left=$(k -n "$NS" get pods -l "platform.lkhun9311.github.io/mltrainingjob=$name" -o name 2>>"$LOG") || left=read-failed
    [ -z "$left" ] && break
    sleep 1
  done
  [ -z "$left" ] || { log "  attempt 1's Pods still there 180 s after Stopping: $left"; return 1; }
  mark "$dir" "a1-gone"
  if [ "$case" = nfs-corrupt-published ]; then
    idle=""
    for n in "${WORKERS[@]}"; do
      [ "$n" = "$(a1_node "$dir" 0)" ] || [ "$n" = "$(a1_node "$dir" 1)" ] || idle=$n
    done
    [ -n "$idle" ] || { void_case "$name" "$dir" "no worker idle in attempt 1"; return 2; }
    # Both writer nodes read both shards of the published step 6 into their caches, so whichever node a rank of
    # attempt 2 lands on holds that rank's shard as it was before the corruption.
    for n in "${WORKERS[@]}"; do
      [ "$n" = "$idle" ] && continue
      k -n "$NS" exec "keep-${n##*-}" -- python /probe/nfs_probe.py warm "$name" >"$dir/helper-warm-${n##*-}.txt" 2>>"$LOG" ||
        { void_case "$name" "$dir" "warming the cache on $n failed"; return 2; }
    done
    mark "$dir" "warmed"
    k -n "$NS" exec "keep-${idle##*-}" -- python /probe/nfs_probe.py corrupt "$name" >"$dir/helper-corrupt.txt" 2>>"$LOG" ||
      { void_case "$name" "$dir" "corrupting from $idle failed"; return 2; }
    mark "$dir" "corrupted-from $idle"
    cordon=$idle
  fi
  case "$case" in nfs-fallback-*) spoil "$case" "$name" "$dir" || return 2 ;; esac
  snapshot "$name" "$dir" held
  mark "$dir" "snapshot"
  if [ "$cordon" = one ]; then
    # Every worker but one, so attempt 2 has a node for one rank and its peer waits Pending; one GPU per worker.
    node=$(a1_node "$dir" 0)
    [ -n "$node" ] || { void_case "$name" "$dir" "no node for attempt 1's rank 0"; return 2; }
    for n in "${WORKERS[@]}"; do
      [ "$n" = "$node" ] && continue
      k cordon "$n" >>"$LOG" 2>&1 || { void_case "$name" "$dir" "cordoning $n failed"; return 2; }
      mark "$dir" "cordoned $n"
    done
  else
    case "$cordon" in rank0) node=$(a1_node "$dir" 0) ;; rank1) node=$(a1_node "$dir" 1) ;; *) node=$cordon ;; esac
    [ -n "$node" ] || { void_case "$name" "$dir" "no node to cordon for '$cordon'"; return 2; }
    k cordon "$node" >>"$LOG" 2>&1 || { void_case "$name" "$dir" "cordoning $node failed"; return 2; }
    mark "$dir" "cordoned $node"
  fi
  release_workload "$wl" || { void_case "$name" "$dir" "finalizer removal from $wl failed"; return 2; }
  mark "$dir" "released"
  case "$case" in
    nfs-rendezvous-*)
      a2_first_started "$name" "$dir" || return 1
      if [ "$case" = nfs-rendezvous-late ]; then
        late_join "$name" "$dir" "$node" || return 2
        wait_for "$name" "$dir" "s.get('phase') == 'Succeeded' and len(a) == 2" "$RDZV_WAIT"
      else
        wait_for "$name" "$dir" "s.get('phase') == 'Failed' and len(a) == 2" "$RDZV_WAIT"
      fi
      ;;
    *) wait_for "$name" "$dir" "s.get('phase') == 'Succeeded' and len(a) == 2" "$CASE_BUDGET" ;;
  esac
}

# spoil changes the published step 6, which LATEST names, while no rank runs: the newest manifest made malformed, or
# naming another directory, or rank 1's shard replaced by a directory of the same name.
# These are check_protocol.py's three fixtures, so what the trainer meets here is what its local check met.
# The change goes through an NFS client on the worker attempt 1 left idle, where attempt 2's rank 1 then runs.
# Made in the export directory behind the server, the first run of these cases left NFS-Ganesha's own cache naming
# rank 1's shard as published, and attempt 2's rank 1 read it whole from a node that had never looked it up.
spoil() {
  local case=$1 name=$2 dir=$3 rel idle="" n
  rel=$(vol "cat '$name/LATEST'" 2>>"$LOG") || { void_case "$name" "$dir" "no LATEST to spoil"; return 2; }
  case "$rel" in a1/00000006-*) ;; *) void_case "$name" "$dir" "LATEST names '$rel', not step 6"; return 2 ;; esac
  for n in "${WORKERS[@]}"; do
    [ "$n" = "$(a1_node "$dir" 0)" ] || [ "$n" = "$(a1_node "$dir" 1)" ] || idle=$n
  done
  [ -n "$idle" ] || { void_case "$name" "$dir" "no worker idle in attempt 1"; return 2; }
  helper_pod "spoil-${idle##*-}" "$idle" shared keep "$name" || { void_case "$name" "$dir" "spoil helper on $idle not created"; return 2; }
  k -n "$NS" wait --for=condition=Ready "pod/spoil-${idle##*-}" --timeout=120s >>"$LOG" 2>&1 ||
    { void_case "$name" "$dir" "spoil helper on $idle not Ready"; return 2; }
  snapshot "$name" "$dir" prespoil
  spoil_record "$name" "$rel" before >>"$dir/spoil.jsonl" || { void_case "$name" "$dir" "reading step 6 before spoiling failed"; return 2; }
  k -n "$NS" exec "spoil-${idle##*-}" -- python /probe/nfs_probe.py spoil "$name" "${case#nfs-fallback-}" >"$dir/helper-spoil.txt" 2>>"$LOG" ||
    { void_case "$name" "$dir" "spoiling from $idle failed"; return 2; }
  spoil_record "$name" "$rel" after >>"$dir/spoil.jsonl" || { void_case "$name" "$dir" "reading step 6 after spoiling failed"; return 2; }
  mark "$dir" "spoiled $rel from $idle"
}

# spoil_record prints one JSON line of what step 6 holds on the storage: its manifest's sha256 and rank 1's file type.
spoil_record() {
  local name=$1 rel=$2 when=$3 out
  out=$(vol "sha256sum '$name/$rel/MANIFEST' | cut -d' ' -f1; stat -c %F '$name/$rel/rank-1.pt'" 2>>"$LOG") || return 1
  python3 -c 'import json, sys
lines = sys.argv[3].splitlines()
print(json.dumps({"when": sys.argv[1], "dir": sys.argv[2], "manifest_sha256": lines[0], "rank1_type": lines[1]}))' \
    "$when" "$rel" "$out"
}

# a2_first_started waits for attempt 2's first rank to run, and marks its Pod and its container's start.
a2_first_started() {
  local name=$1 dir=$2 t0=$SECONDS got
  while ((SECONDS - t0 < 180)); do
    sample "$name" "$dir"
    got=$(k -n "$NS" get pods -l "platform.lkhun9311.github.io/mltrainingjob=$name,platform.lkhun9311.github.io/mltrainingjob-attempt=2" \
      -o json 2>>"$LOG" | python3 -c 'import json, sys
for p in json.load(sys.stdin)["items"]:
    r = ((p.get("status", {}).get("containerStatuses") or [{}])[0].get("state") or {}).get("running")
    if r:
        print(p["metadata"]["name"], r["startedAt"]); break' 2>>"$LOG")
    if [ -n "$got" ]; then
      mark "$dir" "a2-first-started $got"
      return 0
    fi
    sleep 1
  done
  log "  no rank of attempt 2 ran within 180 s of the release"
  return 1
}

# late_join lets attempt 2's waiting rank in LATE_JOIN seconds after the first one started, by uncordoning one worker.
late_join() {
  local name=$1 dir=$2 kept=$3 started at n
  started=$(python3 -c 'import json, sys
for l in open(sys.argv[1]):
    m = json.loads(l)["mark"].split()
    if m[0] == "a2-first-started":
        print(m[2])' "$dir/marks.jsonl")
  at=$(python3 -c 'import datetime, sys
print(int(datetime.datetime.fromisoformat(sys.argv[1].replace("Z", "+00:00")).timestamp()) + int(sys.argv[2]))' "$started" "$LATE_JOIN") ||
    { void_case "$name" "$dir" "no start time for attempt 2's first rank"; return 2; }
  while (($(date +%s) < at)); do sample "$name" "$dir"; sleep 1; done
  for n in "${WORKERS[@]}"; do
    [ "$n" = "$kept" ] && continue
    k uncordon "$n" >>"$LOG" 2>&1 || { void_case "$name" "$dir" "uncordoning $n failed"; return 2; }
    mark "$dir" "uncordoned $n"
    return 0
  done
  void_case "$name" "$dir" "no cordoned worker to uncordon"
  return 2
}

# drive runs one case: it returns 2 when the case is void (its job was refused, or its fault could not be injected),
# and otherwise 0 or 1, both of which are recorded and scored; 1 is a state the case waited for and never reached.
drive() {
  local case=$1 name=$2 dir=$3
  case "$case" in
    reference)
      submit "$name" "$dir" "" || return 2
      wait_for "$name" "$dir" "s.get('phase') == 'Succeeded'" "$CASE_BUDGET"
      ;;
    rank-failed)
      # Rank 1 dies with its shard of step 6 unsynced: the restart must resume from step 5 on a fresh attempt.
      submit "$name" "$dir" "CKPT_FAULT=kill-before-fsync:6:1" || return 2
      wait_for "$name" "$dir" "s.get('phase') == 'Succeeded' and len(a) == 2" "$CASE_BUDGET"
      ;;
    stale-workload)
      # Rank 0 dies at step 8; attempt 1's Workload is held by a finalizer until the hold has been sampled.
      submit "$name" "$dir" "CKPT_FAULT=kill-after-latest:8" || return 2
      wait_for "$name" "$dir" "a[0].get('workloadName') if a else None" 120 || return 1
      local wl
      wl=$(workload_of "$name")
      hold_workload "$wl" || { void_case "$name" "$dir" "finalizer patch on $wl failed"; return 2; }
      mark "$dir" "finalizer-added $wl"
      # What it waits on first may be the Job, which foreground deletion keeps until its dependents are gone; the
      # scorer reads from the samples that the held Workload is among what the attempt waited on.
      wait_for "$name" "$dir" "a[0].get('state') == 'Stopping' and a[0].get('waitingFor')" 180 || return 1
      mark "$dir" "hold-start"
      # Long enough for the ranks' Pods to be gone, so what is left holding the attempt is the Workload.
      hold "$name" "$dir" 60
      mark "$dir" "hold-end"
      release_workload "$wl" || { void_case "$name" "$dir" "finalizer removal from $wl failed"; return 2; }
      wait_for "$name" "$dir" "s.get('phase') == 'Succeeded' and len(a) == 2" "$CASE_BUDGET"
      ;;
    deactivated)
      submit "$name" "$dir" "" || return 2
      wait_for "$name" "$dir" "a[0].get('allRanksReadyAt') if a else None" 180 || return 1
      # Three steps on each of the two ranks.
      wait_steps "$name" "$dir" 6 || return 1
      local dwl
      dwl=$(workload_of "$name")
      k -n "$NS" patch workload "$dwl" --type=merge -p '{"spec":{"active":false}}' >>"$LOG" 2>&1 ||
        { void_case "$name" "$dir" "deactivating $dwl failed"; return 2; }
      mark "$dir" "deactivated $dwl"
      hold "$name" "$dir" 60
      mark "$dir" "hold-end"
      ;;
    node-lost)
      # Rank 1's node is frozen; rank 0's collective times out after 20 s and fails the attempt.
      submit "$name" "$dir" "CKPT_COLLECTIVE_TIMEOUT=20" || return 2
      wait_for "$name" "$dir" "a[0].get('allRanksReadyAt') if a else None" 180 || return 1
      wait_steps "$name" "$dir" 6 || return 1
      local victim
      victim=$(rank_node "$name" 1)
      [ -n "$victim" ] || { void_case "$name" "$dir" "no node for rank 1"; return 2; }
      docker pause "$victim" >>"$LOG" 2>&1 || { void_case "$name" "$dir" "pausing $victim failed"; return 2; }
      PAUSED=$victim
      mark "$dir" "paused $victim"
      # The frozen node's Pods cannot report gone, so the barrier waits on them, or on the Job they keep from going.
      wait_for "$name" "$dir" "a[0].get('state') == 'Stopping' and a[0].get('waitingFor')" 240 || return 1
      mark "$dir" "pods-hold-start"
      hold "$name" "$dir" 20
      mark "$dir" "pods-hold-end"
      k delete node "$victim" --wait=false >>"$LOG" 2>&1 || { void_case "$name" "$dir" "deleting node $victim failed"; return 2; }
      mark "$dir" "node-deleted $victim"
      # Pod garbage collection removes the Pods of a Node that no longer exists; then only the fencing remains.
      wait_for "$name" "$dir" "'to be fenced' in (a[0].get('waitingFor') or '')" 240 || return 1
      mark "$dir" "fence-hold-start"
      hold "$name" "$dir" 30
      mark "$dir" "fence-hold-end"
      k -n "$NS" annotate mltrainingjob "$name" "platform.lkhun9311.github.io/fenced-nodes=$victim" >>"$LOG" 2>&1 || { void_case "$name" "$dir" "annotating the fence failed"; return 2; }
      mark "$dir" "fenced $victim"
      wait_for "$name" "$dir" "s.get('phase') == 'Succeeded' and len(a) == 2" "$CASE_BUDGET"
      ;;
    # Each kill leaves step 6 in a different state; rank 1's node is cordoned, so attempt 2's rank 1 reads its shard
    # through another node's client than the one that wrote it.
    nfs-kill-before-fsync) nfs_restart "$case" "$name" "$dir" shared "CKPT_FAULT=kill-before-fsync:6:1" rank1 none ;;
    nfs-kill-before-manifest) nfs_restart "$case" "$name" "$dir" shared "CKPT_FAULT=kill-before-manifest:6" rank1 none ;;
    nfs-kill-before-latest) nfs_restart "$case" "$name" "$dir" shared "CKPT_FAULT=kill-before-latest:6" rank1 none ;;
    nfs-kill-after-latest) nfs_restart "$case" "$name" "$dir" shared "CKPT_FAULT=kill-after-latest:6" rank1 none ;;
    # Step 6 is published and read into both writer nodes' caches; then bytes in the middle of rank 1's shard are changed,
    # its size kept, through the idle node's client, which is then cordoned, so attempt 2 reads on the warm nodes.
    nfs-corrupt-published) nfs_restart "$case" "$name" "$dir" shared "CKPT_FAULT=kill-after-latest:6" idle keep ;;
    # Step 6 is published, then spoiled on the server before attempt 2 (spoil): every rank must pass over it together
    # and resume from step 5, where the trainer before the fallbacks raised out of its search or took the wrong one.
    nfs-fallback-malformed | nfs-fallback-otherdir | nfs-fallback-unreadable)
      nfs_restart "$case" "$name" "$dir" shared "CKPT_FAULT=kill-after-latest:6" rank1 none ;;
    # Attempt 2 gets one worker, so one rank starts and its peer waits Pending: let in LATE_JOIN s later, or never.
    nfs-rendezvous-late | nfs-rendezvous-never)
      nfs_restart "$case" "$name" "$dir" shared \
        "CKPT_FAULT=kill-after-latest:6 CKPT_RENDEZVOUS_TIMEOUT=$RDZV_TIMEOUT CKPT_COLLECTIVE_TIMEOUT=$COLL_TIMEOUT" one none ;;
    # The control: without the rendezvous setting the join is the collective timeout's, so the lone rank ends near 60 s.
    nfs-rendezvous-never-unset)
      nfs_restart "$case" "$name" "$dir" shared "CKPT_FAULT=kill-after-latest:6 CKPT_COLLECTIVE_TIMEOUT=$COLL_TIMEOUT" one none ;;
    # Probers on every worker look each shard name up before the shard exists; rank 0's node is cordoned, so attempt 2
    # runs on the node no rank wrote from and on rank 1's.
    nfs-vis-efs) nfs_restart "$case" "$name" "$dir" shared "CKPT_FAULT=kill-after-latest:8 CKPT_SHARD_DELAY=1" rank0 watch ;;
    nfs-vis-long) nfs_restart "$case" "$name" "$dir" shared-long "CKPT_FAULT=kill-after-latest:8 CKPT_SHARD_DELAY=1" rank0 watch ;;
    cut-writer | cut-writer-early)
      # A 12 s step keeps attempt 1 training through the cut, the Node going not Ready, its deletion and Pod garbage
      # collection, so the attempt fails because a rank's Pod vanished, not because its training ended first.
      submit "$name" "$dir" "CKPT_STEP_SLEEP=12 CKPT_HEARTBEAT=0.5 CKPT_LINGER=1" || return 2
      start_sampler "$name" "$dir"
      wait_for "$name" "$dir" "a[0].get('allRanksReadyAt') if a else None" 180 || return 1
      # Two published checkpoints, two records on each rank, so attempt 2 has one to resume from whatever the cut does.
      wait_events "$name" "$dir" checkpoint 4 || return 1
      cut_writer "$case" "$name" "$dir"
      ;;
    *) log "unknown case $case"; echo "unknown case" >"$dir/VOID"; return 2 ;;
  esac
}

run_case() {
  local case=$1 name dir
  name="rst-$case-$(date -u +%H%M%S)"
  dir=$OUT/$case
  mkdir -p "$dir"
  log "== case $case as $name"
  drive "$case" "$name" "$dir"
  if [ $? = 2 ]; then
    # A void case may leave helper Pods and a cordoned node, which would decide where the next case runs.
    [ "$STORAGE" = nfs ] && nfs_case_end "$dir"
    return
  fi
  finish "$name" "$dir"
}

for c in "${CASES[@]}"; do run_case "$c"; done
log "== done; scoring"
python3 experiments/distributed-restart/score_kind.py "$OUT" | tee -a "$LOG"
exit "${PIPESTATUS[0]}"
