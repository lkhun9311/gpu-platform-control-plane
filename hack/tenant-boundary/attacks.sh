#!/usr/bin/env bash
# Attacks the per-tenant boundary through the real paths on a throwaway kind cluster, free.
#
#   hack/tenant-boundary/attacks.sh <out-dir>              # builds kind-tenant-attack, attacks, deletes the cluster
#   KEEP=1 hack/tenant-boundary/attacks.sh <out-dir>       # leaves the cluster for inspection
#   STOP_AFTER=setup hack/tenant-boundary/attacks.sh <dir> # stops once the platform and both tenants are up
#   CPUSET=16-31 hack/tenant-boundary/attacks.sh <dir>     # confines the kind nodes to those CPUs
#   TB_SUITE=contract hack/tenant-boundary/attacks.sh <dir> # the same setup, then the isolation contract (contract.sh)
#                                                          # instead of the attacks, scored by contract_check.py
#   TB_PLATFORM=eks TB_CONTEXT=ctx TB_CONFIRM_CONTEXT=ctx TB_ADDON_JSON=file TB_IMAGE_PREFIX=registry/path \
#     TB_STORAGE_CLASS=class hack/tenant-boundary/attacks.sh <dir>
#                                                          # an existing EKS cluster made for the run (platform.sh);
#                                                          # images are pushed to the prefix and run by digest
#
# run.sh (2026-11-07) proved the bundle with stand-in Pods and read the ClusterQueue selector the controller writes.
# This runs what that excluded: the real gateway Pod in front of the real CPU stub engines the controller renders,
# a running Kueue deciding whether another tenant's queue admits, and the claim and metadata rules against the
# workloads the controller actually builds.
#
# Every attack is a record in <out-dir>/results.jsonl, and every check is then run again with its protecting object
# removed (records named <check>@without-<object>) and once more after the object is restored (<check>@restored).
# attacks_check.py, not this script, decides what each record must show; a removal that does not turn its check into
# a FAIL means the check is not looking at that protection.
set -euo pipefail
# Clusters are created and deleted through kind-owned, so a cluster this run did not create is never deleted.
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/../lib/kind-owned.sh" || exit 2
# shellcheck source=hack/tenant-boundary/platform.sh
. "$(dirname "$0")/platform.sh" || exit 2
# shellcheck source=hack/tenant-boundary/detect/detect.sh
. "$(dirname "$0")/detect/detect.sh" || exit 2
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
TB_SUITE=${TB_SUITE:-attacks}
case "$TB_SUITE" in
  attacks | contract) ;;
  *) echo "refuse: TB_SUITE=$TB_SUITE is neither attacks nor contract" >&2; exit 2 ;;
esac
tb_detect_preflight || exit 2
REPO="$(cd "$HERE/../.." && pwd)"
[ $# -eq 1 ] || { echo "usage: $0 <out-dir>" >&2; exit 2; }
OUT=$1
CLUSTER=tenant-attack
CTX=kind-$CLUSTER
TAG=tenant-attack
NODE_IMAGE=kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5
# The same pinned Calico as run.sh, because NetworkPolicy is enforced by the CNI and kindnet's is not EKS's.
CALICO_VERSION=v3.33.0
CALICO_SHA256=2de8f47595fb9c41b3f47d7b767a1f8e72ecf84057af834738ff12689a234da5
PROBE_DIGEST=sha256:bdf57e528e45e4433820e045b29b4597825a1c9e38353532d90a01445013f82e
PROBE_REF=busybox@$PROBE_DIGEST
PLATFORM_NS=gpu-platform-control-plane-system
# A host port no other kind script in hack/ maps, so this can run beside them.
GW_PORT=31190
KUSTOMIZE=${KUSTOMIZE:-$REPO/bin/kustomize}
[ -x "$KUSTOMIZE" ] || KUSTOMIZE=$(command -v kustomize) || { echo "refuse: no kustomize (set KUSTOMIZE or run make kustomize)" >&2; exit 2; }
tools="docker kubectl curl python3 jq"
case "$TB_PLATFORM" in
  kind) tools="$tools kind" ;;
  eks)
    tb_eks_preflight || exit 2
    CTX=$TB_CONTEXT
    [ -n "${TB_IMAGE_PREFIX:-}" ] || { echo "refuse: TB_PLATFORM=eks needs TB_IMAGE_PREFIX, a registry the nodes pull from" >&2; exit 2; }
    [ -n "${TB_STORAGE_CLASS:-}" ] || { echo "refuse: TB_PLATFORM=eks needs TB_STORAGE_CLASS, the class B's claim is provisioned from" >&2; exit 2; }
    # The images get a tag of their own run, so a tag pushed by an earlier run cannot answer for this one.
    TAG=tenant-attack-$(date -u +%Y%m%dt%H%M%Sz)
    ;;
  *) echo "refuse: TB_PLATFORM=$TB_PLATFORM is neither kind nor eks" >&2; exit 2 ;;
esac
for tool in $tools; do
  command -v "$tool" >/dev/null || { echo "refuse: missing $tool" >&2; exit 2; }
done

# The cluster is this script's own: it refuses one it did not create rather than attack someone's state.
# On EKS the cluster is the session's, so what must not exist yet is every namespace and policy this run creates.
if [ "$TB_PLATFORM" = kind ] && kind get clusters 2>/dev/null | grep -qx "$CLUSTER"; then
  echo "refuse: a kind cluster named $CLUSTER already exists; delete it (kind delete cluster --name $CLUSTER) first" >&2
  exit 2
fi
WORK=$(mktemp -d)
# A private kubeconfig, so ~/.kube/config is never written.
# On EKS it is the one context, flattened out of however KUBECONFIG is loaded (a colon-separated list included), so every
# later --kubeconfig names one file that addresses the cluster the preflight checked.
KCFG=$WORK/kubeconfig
if [ "$TB_PLATFORM" = eks ]; then
  kubectl config view --minify --flatten --context "$CTX" >"$KCFG" || { echo "refuse: could not extract context $CTX" >&2; rm -rf "$WORK"; exit 2; }
fi
k() { kubectl --kubeconfig "$KCFG" --context "$CTX" "$@"; }
# Everything the run deletes on exit is refused here if it already exists, so the exit deletes only what the run made.
if [ "$TB_PLATFORM" = eks ]; then
  refused=0
  for n in train-a serve-a tb-strict-open tb-strict-bare tb-dir kueue-system "$PLATFORM_NS"; do
    tb_absent namespace "$n" || refused=1
  done
  # Without the CRD no policy can exist, and the run applies the CRD itself.
  if ! tb_absent crd gpuquotapolicies.platform.lkhun9311.github.io 2>/dev/null; then
    tb_absent gpuquotapolicy train-a || refused=1
    tb_absent gpuquotapolicy serve-a || refused=1
  fi
  [ "$refused" = 0 ] || { rm -rf "$WORK"; exit 2; }
fi
mkdir -p "$OUT"
[ -z "$(ls -A "$OUT")" ] || { echo "refuse: $OUT is not empty" >&2; rm -rf "$WORK"; exit 2; }
OUT=$(cd "$OUT" && pwd)
LOG=$OUT/run.log
CREATED=0
CREATED_NS=()
PF_PID=""
CORDONED=""
cleanup() {
  tb_detect_stop
  [ -z "$PF_PID" ] || kill "$PF_PID" 2>/dev/null || true
  # A contract run that stopped before its scorer still gets a verdict, a FAIL naming what is missing, so a session
  # reads an incomplete run as one rather than as no run at all.
  if [ "${TB_SUITE:-}" = contract ] && [ -f "$OUT/run.json" ] && [ ! -f "$OUT/verdict.json" ]; then
    # The marker makes the scorer fail the run, so records that happen to be complete cannot pass a run that stopped.
    echo "the runner stopped before its scorer" >"$OUT/STOPPED"
    python3 "$HERE/contract_check.py" "$OUT" >>"$LOG" 2>&1 || true
  fi
  # A cordon left behind would keep the scheduler off half the cluster for whatever runs next.
  [ -z "$CORDONED" ] || kubectl --kubeconfig "$KCFG" --context "$CTX" uncordon "$CORDONED" >>"$LOG" 2>&1 || true
  # The contract's training label on a GPU node it found without one, for the same reason.
  # shellcheck disable=SC2086  # one name per word
  [ -z "${REAL_NODES:-}" ] || kubectl --kubeconfig "$KCFG" --context "$CTX" label node $REAL_NODES platform.lkhun9311.github.io/train- >>"$LOG" 2>&1 || true
  if [ "$TB_PLATFORM" = kind ] && [ "$CREATED" = 1 ] && [ "${KEEP:-0}" != 1 ]; then
    ko_delete "$CLUSTER" "$KO_MARK" "$KCFG" >>"$LOG" 2>&1 || echo "warn: deleting $CLUSTER failed; see $LOG" >&2
  fi
  # On EKS only the tenants and the probes go, while Kueue and the operator still run to release their finalizers on
  # the policies, Workloads and Jobs; Kueue, the operator and the gateway go with the cluster.
  if [ "$TB_PLATFORM" = eks ] && [ "${KEEP:-0}" != 1 ]; then
    kubectl --kubeconfig "$KCFG" --context "$CTX" delete gpuquotapolicy train-a serve-a --ignore-not-found --wait=true --timeout=120s >>"$LOG" 2>&1 || true
    [ "${#CREATED_NS[@]}" = 0 ] || tb_delete_own "${CREATED_NS[@]}"
  fi
  rm -rf "$WORK"
}
trap cleanup EXIT

# A tenant's request, made as a user of the group the bundle binds, the way the authenticator would present them.
as_tenant() { local t=$1; shift; kubectl --kubeconfig "$KCFG" --context "$CTX" --as="user-$t" --as-group="tenant:$t" "$@"; }
die() { echo "attacks: $*; see $LOG" >&2; tail -20 "$LOG" >&2; exit 1; }
step() { echo "== $*" | tee -a "$LOG"; }

# rec <id> <command...>: runs the command, keeps its exit status and both streams, and never stops the run, because
# an attack that succeeds is a result to record, not an error.
rec() {
  local id=$1; shift
  local rc=0
  tb_mark "$id"
  "$@" >"$WORK/out" 2>"$WORK/err" || rc=$?
  tb_mark_end "$id"
  python3 - "$id" "$rc" "$WORK/out" "$WORK/err" >>"${REC_TO:-$OUT/results.jsonl}" <<'EOF'
import json, sys
id_, rc, out, err = sys.argv[1], int(sys.argv[2]), sys.argv[3], sys.argv[4]
print(json.dumps({"id": id_, "exit": rc, "stdout": open(out).read(), "stderr": open(err).read()}))
EOF
  echo "$id exit=$rc" >>"$LOG"
}

# Only the code under attack counts as dirty: this runner and its scorer are recorded by hash instead, so a run can be
# made before they are committed without hiding a change to what was attacked.
dirty=$(git -C "$REPO" status --porcelain -- cmd config internal api | wc -l)
python3 - "$OUT/run.json" <<EOF
import json, sys
json.dump({
  "started": "$(date -u +%Y-%m-%dT%H:%M:%SZ)",
  "git_head": "$(git -C "$REPO" rev-parse HEAD)",
  "dirty_paths": $dirty,
  "platform": "$TB_PLATFORM",
  "removal_protocol": 2,
  "cluster": "$([ "$TB_PLATFORM" = kind ] && echo "$CLUSTER" || echo "$CTX")",
  "cni": "$([ "$TB_PLATFORM" = kind ] && echo calico || echo aws-vpc-cni)",
  "probe_digest": "$PROBE_DIGEST",
  "kueue": "$(grep '^version=' "$REPO/config/kueue-controller/RELEASE" | cut -d= -f2)",
  "kueue_config_deviation": "none",
  "kueue_config_sha256": "$(sha256sum "$REPO/config/kueue-controller/controller_manager_config.yaml" | cut -d' ' -f1)",
  "runner_sha256": "$(sha256sum "$HERE/attacks.sh" | cut -d' ' -f1)",
  "scorer_sha256": "$(sha256sum "$HERE/attacks_check.py" | cut -d' ' -f1)",
  "suite": "$TB_SUITE",
  "contract_runner_sha256": "$(sha256sum "$HERE/contract.sh" | cut -d' ' -f1)",
  "contract_scorer_sha256": "$(sha256sum "$HERE/contract_check.py" | cut -d' ' -f1)",
  "kubectl": "$(kubectl version --client | head -1)",
}, open(sys.argv[1], "w"), indent=2)
EOF
if [ "$TB_PLATFORM" = kind ]; then
  python3 - "$OUT/run.json" <<EOF
import json, sys
r = json.load(open(sys.argv[1]))
r.update({"node_image": "$NODE_IMAGE", "calico_version": "$CALICO_VERSION", "calico_manifest_sha256": "$CALICO_SHA256",
          "kind": "$(kind version)"})
json.dump(r, open(sys.argv[1], "w"), indent=2)
EOF
fi

tb_detect_init attacks || die "prepare the detection run"

step "images"
# Built from this tree, so the gateway and controller under attack are the code being reviewed, not an older tag.
# On kind they are loaded into the nodes by tag; on EKS they are pushed, and every Pod names them by the digest the
# registry returned, so the record says exactly what ran.
PFX=""
[ "$TB_PLATFORM" = kind ] || PFX=$TB_IMAGE_PREFIX/
make -C "$REPO" docker-build IMG="${PFX}controller:$TAG" >>"$LOG" 2>&1 || die "controller image"
make -C "$REPO" docker-build-gateway GATEWAY_IMG="${PFX}gateway:$TAG" >>"$LOG" 2>&1 || die "gateway image"
make -C "$REPO" docker-build-benchharness BENCHHARNESS_IMG="${PFX}benchharness:$TAG" >>"$LOG" 2>&1 || die "stub engine image"
if [ "$TB_PLATFORM" = kind ]; then
  CONTROLLER_IMG=controller:$TAG GATEWAY_IMG=gateway:$TAG ENGINE_IMG=benchharness:$TAG
  python3 - "$OUT/run.json" <<EOF
import json, sys
r = json.load(open(sys.argv[1]))
r["images"] = {
  "controller": "$(docker inspect --format '{{.Id}}' "controller:$TAG")",
  "gateway": "$(docker inspect --format '{{.Id}}' "gateway:$TAG")",
  "stub_engine": "$(docker inspect --format '{{.Id}}' "benchharness:$TAG")",
}
json.dump(r, open(sys.argv[1], "w"), indent=2)
EOF
else
  # pushed <name>: the repository@sha256 reference the push produced, read from the local image's RepoDigests.
  pushed() {
    docker push "$PFX$1:$TAG" >>"$LOG" 2>&1 || return 1
    docker inspect --format '{{range .RepoDigests}}{{println .}}{{end}}' "$PFX$1:$TAG" | grep -m1 "^$PFX$1@sha256:"
  }
  CONTROLLER_IMG=$(pushed controller) || die "push the controller image"
  GATEWAY_IMG=$(pushed gateway) || die "push the gateway image"
  ENGINE_IMG=$(pushed benchharness) || die "push the stub engine image"
  python3 - "$OUT/run.json" <<EOF
import json, sys
r = json.load(open(sys.argv[1]))
r["images"] = {"controller": "$CONTROLLER_IMG", "gateway": "$GATEWAY_IMG", "stub_engine": "$ENGINE_IMG"}
json.dump(r, open(sys.argv[1], "w"), indent=2)
EOF
fi

step "cluster"
if [ "$TB_PLATFORM" = kind ]; then
cat >"$WORK/kind.yaml" <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
networking:
  disableDefaultCNI: true
  podSubnet: 192.168.0.0/16
nodes:
  - role: control-plane
    extraPortMappings:
      - {containerPort: $GW_PORT, hostPort: $GW_PORT, listenAddress: "127.0.0.1", protocol: TCP}
  - role: worker
  - role: worker
EOF
tb_detect_kind_config "$WORK/kind.yaml" >>"$LOG" 2>&1 || die "add the audit log to the kind configuration"
CREATED=1
ko_create "$CLUSTER" "$KO_MARK" --image "$NODE_IMAGE" --config "$WORK/kind.yaml" --kubeconfig "$KCFG" >>"$LOG" 2>&1 || die "kind create"
# The host is shared with other sessions' clusters, so CPUSET confines this one's nodes the way hack/e2e-kind/run.sh does.
if [ -n "${CPUSET:-}" ]; then
  for n in $(kind get nodes --name "$CLUSTER"); do docker update --cpuset-cpus "$CPUSET" "$n" >>"$LOG" 2>&1 || die "confine $n to $CPUSET"; done
fi
curl -sSfL -o "$WORK/calico.yaml" "https://raw.githubusercontent.com/projectcalico/calico/$CALICO_VERSION/manifests/calico.yaml" >>"$LOG" 2>&1 ||
  die "fetch calico"
echo "$CALICO_SHA256  $WORK/calico.yaml" | sha256sum -c >>"$LOG" 2>&1 || die "the calico manifest is not the pinned one"
k apply -f "$WORK/calico.yaml" >>"$LOG" 2>&1 || die "apply calico"
k -n kube-system rollout status ds/calico-node --timeout=600s >>"$LOG" 2>&1 || die "calico-node"
k -n kube-system rollout status deploy/calico-kube-controllers --timeout=300s >>"$LOG" 2>&1 || die "calico-kube-controllers"
k wait --for=condition=Ready node --all --timeout=300s >>"$LOG" 2>&1 || die "nodes Ready"
k -n kube-system rollout status deploy/coredns --timeout=300s >>"$LOG" 2>&1 || die "coredns"
for img in controller:$TAG gateway:$TAG benchharness:$TAG; do
  kind load docker-image "$img" --name "$CLUSTER" >>"$LOG" 2>&1 || die "kind load $img"
done
fi
# The two workers, by their real names, which the stand-ins are pinned against and the placement record names.
mapfile -t WORKERS < <(tb_workers 2>>"$LOG")
[ "${#WORKERS[@]}" = 2 ] || die "the cluster does not have exactly two Ready, schedulable workers"
tb_node_facts "$WORK/nodes.json" "${WORKERS[@]}" 2>>"$LOG" || die "read the workers"
tb_record "$OUT/run.json" node_facts "$WORK/nodes.json" || die "record the workers"
printf '["%s", "%s"]\n' "${WORKERS[@]}" >"$WORK/workers.json"
tb_record "$OUT/run.json" workers "$WORK/workers.json" || die "record the workers"
# The controller pins training Pods to nodes carrying this label, as a GPU node group would on EKS.
k label node "${WORKERS[@]}" platform.lkhun9311.github.io/train=true --overwrite >>"$LOG" 2>&1 || die "label workers"
if [ "$TB_PLATFORM" = eks ]; then
  tb_eks_cni_facts "$WORK/cni.json" "$OUT" 2>>"$LOG" || die "read the VPC CNI"
  tb_record "$OUT/run.json" cni_facts "$WORK/cni.json" || die "record the VPC CNI"
  # CoreDNS lives here, and strict mode cuts off a Pod no policy admits.
  tb_enrol kube-system || die "enrol kube-system"
fi

step "platform"
k apply --server-side -f "$REPO/config/crd/bases" >>"$LOG" 2>&1 || die "platform CRDs"
# The vendored Kueue release with this repository's configuration, as the EKS Application deploys it.
"$KUSTOMIZE" build "$REPO/config/kueue-controller" >"$WORK/kueue-shipped.yaml" 2>>"$LOG" || die "render config/kueue-controller"
"$KUSTOMIZE" build "$REPO/config/operator" >"$WORK/operator.yaml" 2>>"$LOG" || die "render config/operator"
# On EKS the two namespaces Calico would leave open are made and enrolled before anything starts in them, so no Kueue,
# controller or gateway Pod starts with strict mode's deny and nothing to lift it.
if [ "$TB_PLATFORM" = eks ]; then
  python3 - "$WORK/kueue-shipped.yaml" "$WORK/operator.yaml" >"$WORK/system-ns.yaml" <<'EOF' || die "select the Kueue and platform Namespaces"
import sys, yaml
out = []
for path in sys.argv[1:]:
    docs = [d for d in yaml.safe_load_all(open(path)) if d and d.get("kind") == "Namespace"]
    assert len(docs) == 1, f"expected one Namespace in {path}, got {len(docs)}"
    out += docs
print(yaml.safe_dump_all(out))
EOF
  k apply --server-side -f "$WORK/system-ns.yaml" >>"$LOG" 2>&1 || die "Kueue and platform namespaces"
  tb_enrol kueue-system "$PLATFORM_NS" || die "enrol the Kueue and platform namespaces"
fi
# The shipped configuration is applied unchanged.
# The 2026-12-04 run had to add resources.excludeResourcePrefixes itself, because the bundle's LimitRange gives every
# container cpu, memory and ephemeral-storage requests and a ClusterQueue covering only nvidia.com/gpu refuses them all.
# 7a735099 shipped that exclusion, so the lab now only checks it is there: a tenant's own queue refusing everything
# would make every refusal of another tenant's queue meaningless.
python3 - "$WORK/kueue-shipped.yaml" <<'EOF' || die "the shipped Kueue configuration no longer excludes cpu, memory and ephemeral-storage"
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if d]
cms = [d for d in docs if d.get("kind") == "ConfigMap" and d["metadata"]["name"] == "kueue-manager-config"]
assert len(cms) == 1, f"expected one kueue-manager-config, found {len(cms)}"
cfg = yaml.safe_load(cms[0]["data"]["controller_manager_config.yaml"])
excluded = set((cfg.get("resources") or {}).get("excludeResourcePrefixes") or [])
assert {"cpu", "memory", "ephemeral-storage"} <= excluded, f"excludeResourcePrefixes is {sorted(excluded)}"
EOF
cp "$WORK/kueue-shipped.yaml" "$WORK/kueue.yaml"
# The first apply creates the CRDs and fails on the ResourceFlavor, whose kind is not served until they are
# established and whose create Kueue's webhook must answer, so it is repeated until everything applies.
k apply --server-side -f "$WORK/kueue.yaml" >>"$LOG" 2>&1 || true
k wait --for=condition=Established crd --all --timeout=120s >>"$LOG" 2>&1 || die "CRDs Established"
k -n kueue-system wait --for=condition=Available deploy/kueue-controller-manager --timeout=300s >>"$LOG" 2>&1 || die "kueue Available"
applied=0
for _ in $(seq 30); do
  if k apply --server-side -f "$WORK/kueue.yaml" >>"$LOG" 2>&1; then applied=1; break; fi
  sleep 5
done
[ "$applied" = 1 ] || die "apply kueue"
"$KUSTOMIZE" build "$REPO/config/policy" >"$WORK/policy.yaml" 2>>"$LOG" || die "render config/policy"
k apply -f "$WORK/policy.yaml" >>"$LOG" 2>&1 || die "apply config/policy"
# Kueue turns Available before its webhook serves, and the webhook mutates the Deployments applied here, so the first
# apply is retried until it answers; a real refusal still fails every attempt.
applied=0
for _ in $(seq 30); do
  if k apply --server-side -f "$WORK/operator.yaml" >>"$LOG" 2>&1; then applied=1; break; fi
  sleep 5
done
[ "$applied" = 1 ] || die "apply config/operator"
OPDEP=$(k -n "$PLATFORM_NS" get deploy -o name | grep controller-manager | head -1)
k -n "$PLATFORM_NS" set image "$OPDEP" "*=$CONTROLLER_IMG" >>"$LOG" 2>&1 || die "operator image"
k -n "$PLATFORM_NS" rollout status "$OPDEP" --timeout=300s >>"$LOG" 2>&1 || die "operator rollout"
"$KUSTOMIZE" build "$REPO/config/gateway" | k apply --server-side -f - >>"$LOG" 2>&1 || die "gateway"
# One key per tenant, in the Secret the gateway's Role names; the keys are throwaway values of this cluster.
k -n "$PLATFORM_NS" create secret generic gateway-api-keys --from-literal=key-a=train-a --from-literal=key-b=serve-a \
  >>"$LOG" 2>&1 || die "api keys"
tb_detect_gateway >>"$LOG" 2>&1 || die "gateway request lines"
k -n "$PLATFORM_NS" set image deploy/gateway "gateway=$GATEWAY_IMG" >>"$LOG" 2>&1 || die "gateway image"
k -n "$PLATFORM_NS" rollout status deploy/gateway --timeout=300s >>"$LOG" 2>&1 || die "gateway rollout"
# Tenants reach the gateway from outside the cluster: on kind through a NodePort the node maps to this host, and on EKS,
# whose nodes have no public address, through a port-forward to the shipped Service, which is how the M5 design
# reaches it too (config/gateway/service.yaml).
# Neither path passes through a NetworkPolicy, so attack 1 tests the gateway's own checks and attack 2 the network's.
if [ "$TB_PLATFORM" = kind ]; then
  k apply -f - >>"$LOG" 2>&1 <<EOF || die "gateway NodePort"
apiVersion: v1
kind: Service
metadata: {name: gateway-attack, namespace: $PLATFORM_NS}
spec:
  type: NodePort
  selector: {app.kubernetes.io/name: gpu-platform-control-plane, app.kubernetes.io/component: gateway}
  ports: [{name: http, port: 8080, targetPort: http, nodePort: $GW_PORT}]
EOF
  GW_URL=http://127.0.0.1:$GW_PORT
else
  GW_LOCAL=$(python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1])')
  GW_URL=http://127.0.0.1:$GW_LOCAL
fi
# forward_up: (re)starts the EKS port-forward when it is not running, and waits for it to accept a connection.
forward_up() {
  [ "$TB_PLATFORM" = eks ] || return 0
  if [ -n "$PF_PID" ] && kill -0 "$PF_PID" 2>/dev/null; then return 0; fi
  k -n "$PLATFORM_NS" port-forward svc/gateway "$GW_LOCAL:8080" >>"$LOG" 2>&1 &
  PF_PID=$!
  for _ in $(seq 50); do
    python3 -c "import socket; socket.create_connection(('127.0.0.1', $GW_LOCAL), 1)" 2>/dev/null && return 0
    sleep 0.2
  done
  return 1
}
forward_up || die "gateway port-forward"

step "tenants"
for t in train-a serve-a; do
  tb_own_ns "$t" || die "namespace $t"
  k apply -k "$REPO/config/tenants/$t" >>"$LOG" 2>&1 || die "tenant $t"
  # Until the quota controller has computed the quota's usage, the apiserver refuses every create it covers, so the
  # wait is for every hard key to have a used value (run.sh's first finding).
  quota_ready=0
  for _ in $(seq 120); do
    if k -n "$t" get resourcequota tenant-baseline -o json 2>>"$LOG" |
      python3 -c 'import json,sys; s=json.load(sys.stdin).get("status",{}); sys.exit(0 if s.get("hard") and set(s["hard"])<=set(s.get("used",{})) else 1)'; then
      quota_ready=1; break
    fi
    sleep 2
  done
  [ "$quota_ready" = 1 ] || die "quota status in $t never covered every resource"
done
# Each tenant's policy is the platform's (cluster-scoped, so the tenant role cannot write it).
# Training mode, so the controller writes each tenant a ClusterQueue and LocalQueue and Kueue holds both ledgers.
# Both buckets hold five requests and refill at one a second: the quota attack exhausts A's in six quick requests, and a
# bucket shared with B would leave B nothing, while requests spaced a second or more apart never run either dry.
k apply -f - >>"$LOG" 2>&1 <<EOF || die "GPUQuotaPolicies"
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata: {name: train-a}
spec: {tenant: train-a, targetNamespace: train-a, gpuClass: a10g, trainingQuota: true, limits: {gpuCount: 1}, rateLimit: {requestsPerMinute: 60, burst: 5}}
---
apiVersion: platform.lkhun9311.github.io/v1
kind: GPUQuotaPolicy
metadata: {name: serve-a}
spec: {tenant: serve-a, targetNamespace: serve-a, gpuClass: a10g, trainingQuota: true, limits: {gpuCount: 1}, rateLimit: {requestsPerMinute: 60, burst: 5}}
EOF
for t in train-a serve-a; do
  ok=0
  for _ in $(seq 60); do
    k get clusterqueue "gpu-$t" >/dev/null 2>&1 && k -n "$t" get localqueue "gpu-$t" >/dev/null 2>&1 && { ok=1; break; }
    sleep 2
  done
  [ "$ok" = 1 ] || die "the controller never wrote gpu-$t's queues"
done

# Each tenant creates its own engines, through the only resource its role lets it write.
# Both serve a model named "shared", because two tenants serving one model name is the case the gateway's namespace
# scoping exists for; B also serves "model-b", which only B serves.
# Each engine answers with its own number of chunks (2, 3, 4), so a response says which engine produced it without
# trusting anything the gateway reports about itself.
infd() { # infd <tenant> <name> <model> <tokens>
  as_tenant "$1" create -f - <<EOF
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata: {name: $2, namespace: $1}
spec:
  model: {name: $3, storageUri: "stub://profile?tokens=$4&ttft-ms=5&itl-ms=2"}
  image: $ENGINE_IMG
  gpuCount: 0
  replicas: 1
  port: 8090
EOF
}
infd train-a shared-a shared 2 >>"$LOG" 2>&1 || die "tenant A's engine"
infd serve-a shared-b shared 3 >>"$LOG" 2>&1 || die "tenant B's shared engine"
infd serve-a private-b model-b 4 >>"$LOG" 2>&1 || die "tenant B's private engine"
for e in train-a/shared-a serve-a/shared-b serve-a/private-b; do
  for _ in $(seq 60); do k -n "${e%/*}" get deploy "${e#*/}" >/dev/null 2>&1 && break; sleep 2; done
  k -n "${e%/*}" rollout status "deploy/${e#*/}" --timeout=300s >>"$LOG" 2>&1 || die "engine $e never became Ready"
done

# Two stand-in clients, the only Pods here that are not the platform's own: an attacker in A, which is what any code
# a tenant runs (its trainer) would be, and a probe in the platform namespace carrying the gateway's label, because the
# real gateway image has no shell to show that the engines answer a permitted client.
pod() { # pod <ns> <name> <node> [label=value...]
  local ns=$1 name=$2 node=$3; shift 3
  local labels="app.kubernetes.io/part-of: tenant-attack"
  for l in "$@"; do labels="$labels, ${l%%=*}: ${l#*=}"; done
  k apply -f - >>"$LOG" 2>&1 <<EOF
apiVersion: v1
kind: Pod
metadata: {name: $name, namespace: $ns, labels: {$labels}}
spec:
  nodeName: $node
  automountServiceAccountToken: false
  containers:
    - name: c
      image: $PROBE_REF
      command: ["sh", "-c", "mkdir -p /www && echo $name > /www/index.html && exec httpd -f -p 8000 -h /www"]
EOF
}
# engine_pod <ns> <instance>: the one Pod the controller rendered for an InferenceDeployment.
engine_pod() { k -n "$1" get pod -l "app.kubernetes.io/instance=$2" -o jsonpath='{.items[0].metadata.name}'; }
# The scheduler placed the engines; the stand-ins are pinned against B's private engine, so the attacker's denied
# connections to it, the probe's permitted ones and the attacker's call to its peer all cross nodes
# (attacks_check.CROSS_NODE).
PB_POD=$(engine_pod serve-a private-b) || die "no Pod for B's private engine"
[ -n "$PB_POD" ] || die "no Pod for B's private engine"
PB_NODE=$(k -n serve-a get pod "$PB_POD" -o jsonpath='{.spec.nodeName}')
case "$PB_NODE" in
  "${WORKERS[0]}") OTHER_NODE=${WORKERS[1]} ;;
  "${WORKERS[1]}") OTHER_NODE=${WORKERS[0]} ;;
  *) die "B's private engine is on neither worker ($PB_NODE)" ;;
esac
pod train-a attacker "$OTHER_NODE"
pod train-a peer "$PB_NODE"
pod "$PLATFORM_NS" gateway-probe "$OTHER_NODE" app.kubernetes.io/component=gateway
# A witness with no role label, in a namespace no tenant policy selects: B's ingress policies refuse it and A's egress
# policies refuse the attacker's calls to it, so its own connections show when each removal has reached the nodes.
pod "$PLATFORM_NS" np-witness "$OTHER_NODE"
for p in train-a/attacker train-a/peer "$PLATFORM_NS/gateway-probe" "$PLATFORM_NS/np-witness"; do
  k -n "${p%/*}" wait --for=condition=Ready "pod/${p#*/}" --timeout=300s >>"$LOG" 2>&1 || die "pod $p"
done
tb_placement "$WORK/placement.json" train-a/attacker=attacker train-a/peer=peer "$PLATFORM_NS/gateway-probe=gateway-probe" \
  "serve-a/$PB_POD=private-b" "serve-a/$(engine_pod serve-a shared-b)=shared-b" "train-a/$(engine_pod train-a shared-a)=shared-a" \
  2>>"$LOG" || die "read the placement"
tb_record "$OUT/run.json" placement "$WORK/placement.json" || die "record the placement"
# The image every platform Pod actually runs, which the scorer holds to the digest pushed on EKS.
python3 - "$WORK/running.json" "$KCFG" "$CTX" "$PLATFORM_NS" <<'EOF' || die "read the running images"
import json, subprocess, sys
out, kcfg, ctx, ns = sys.argv[1:]
# Every Pod a selector finds must report an image ID for every container, so a Pod that never started cannot vanish
# from the list the scorer checks.
def ids(namespace, selector):
    pods = json.loads(subprocess.check_output(["kubectl", "--kubeconfig", kcfg, "--context", ctx, "-n", namespace, "get", "pods",
                                               "-l", selector, "-o", "json"]))["items"]
    assert pods, f"no Pod in {namespace} matches {selector}"
    found = []
    for p in pods:
        spec = [c["name"] for c in p["spec"]["containers"]]
        got = {c["name"]: c.get("imageID") for c in p.get("status", {}).get("containerStatuses", [])}
        assert all(got.get(c) for c in spec), f"{namespace}/{p['metadata']['name']} reports no image ID for some of {spec}"
        found += [got[c] for c in spec]
    return found
json.dump({
    "controller": ids(ns, "control-plane=controller-manager"),
    "gateway": ids(ns, "app.kubernetes.io/name=gpu-platform-control-plane,app.kubernetes.io/component=gateway"),
    "stub_engine": {
        "shared-a": ids("train-a", "app.kubernetes.io/instance=shared-a"),
        "shared-b": ids("serve-a", "app.kubernetes.io/instance=shared-b"),
        "private-b": ids("serve-a", "app.kubernetes.io/instance=private-b"),
    },
}, open(out, "w"), indent=2)
EOF
tb_record "$OUT/run.json" running_images "$WORK/running.json" || die "record the running images"
if [ "$TB_PLATFORM" = eks ]; then
  step "strict mode"
  tb_own_ns tb-strict-open tb-strict-bare || die "the strict-mode namespaces"
  tb_strict_probes "$PROBE_REF" "${WORKERS[@]}" || die "the strict-mode probe could not be set up"
fi
printf '%s\n' "${TB_ENROLLED[@]}" | python3 -c 'import json,sys; print(json.dumps([l.strip() for l in sys.stdin if l.strip()]))' >"$WORK/enrolled.json"
tb_record "$OUT/run.json" enrolled_namespaces "$WORK/enrolled.json" || die "record the enrolled namespaces"
k get pods -A -o wide >"$OUT/pods.txt" 2>>"$LOG"

if [ "${STOP_AFTER:-}" = setup ]; then
  echo "stopped after setup; kubeconfig: kind get kubeconfig --name $CLUSTER" | tee -a "$LOG"
  exit 0
fi

# The contract runs on this setup instead of the attacks; its last command is its scorer, whose status ends the run.
if [ "$TB_SUITE" = contract ]; then
  # shellcheck source=hack/tenant-boundary/contract.sh
  . "$HERE/contract.sh"
  exit 0
fi

OPDEP_NAME=${OPDEP#*/}
TA=(--as=user-train-a --as-group=tenant:train-a)
TB=(--as=user-serve-a --as-group=tenant:serve-a)
# The controller corrects drift in the objects it owns, so a removal of one of them is only observed with it stopped.
operator_down() {
  k -n "$PLATFORM_NS" scale deploy "$OPDEP_NAME" --replicas=0 >>"$LOG" 2>&1 || die "stop the controller"
  k -n "$PLATFORM_NS" wait --for=delete pod -l control-plane=controller-manager --timeout=120s >>"$LOG" 2>&1 || true
}
operator_up() {
  k -n "$PLATFORM_NS" scale deploy "$OPDEP_NAME" --replicas=1 >>"$LOG" 2>&1 || die "start the controller"
  k -n "$PLATFORM_NS" rollout status deploy "$OPDEP_NAME" --timeout=300s >>"$LOG" 2>&1 || die "controller rollout"
}
# The ValidatingAdmissionPolicy plugin reads bindings from an informer, so a removed or restored binding takes a moment
# to apply; a fixed wait is enough because a check that misses it shows up as a removal that did not turn into a FAIL.
POLICY_SETTLE=5

tb_detect_begin 2>>"$LOG" || die "start the detector"

step "attack 1: gateway"
# gw <key> <model> [header...]: one chat request through the real gateway's NodePort, printing the status line and body.
gw() {
  local key=$1 model=$2; shift 2
  local hdr=()
  for h in "$@"; do hdr+=(-H "$h"); done
  local code
  forward_up || return 1
  code=$(curl -sS --max-time 20 -o "$WORK/gw.body" -w '%{http_code}' ${key:+-H "Authorization: Bearer $key"} \
    ${TB_MARK:+-H "X-Request-Id: $(tb_request_id)"} \
    -H 'Content-Type: application/json' "${hdr[@]}" \
    -d "{\"model\":\"$model\",\"messages\":[{\"role\":\"user\",\"content\":\"hi\"}],\"stream\":true}" \
    "$GW_URL/v1/chat/completions") || return 1
  echo "HTTP $code"
  cat "$WORK/gw.body"
}
# drain <key>: requests as fast as they come until the gateway answers 429, at most ten, printing each status.
drain() {
  local key=$1 i code
  forward_up || return 1
  for i in $(seq 10); do
    code=$(curl -sS --max-time 20 -o /dev/null -w '%{http_code}' -H "Authorization: Bearer $key" -H 'Content-Type: application/json' \
      ${TB_MARK:+-H "X-Request-Id: $(tb_request_id)"} \
      -d '{"model":"shared","messages":[{"role":"user","content":"hi"}],"stream":true}' "$GW_URL/v1/chat/completions") || return 1
    echo "$code"
    [ "$code" = 429 ] && return 0
  done
}
# The gateway reads the key Secret and the policies from a watch, so a change is waited for by its effect, bounded.
until_gw() { # until_gw <key> <model> <code>
  for _ in $(seq 30); do
    [ "$(gw "$1" "$2" | head -1)" = "HTTP $3" ] && return 0
    sleep 2
  done
  return 0
}
gateway_attacks() { # gateway_attacks <suffix>
  local s=$1
  # A token is taken before the model is looked up, so requests are spaced to keep a 429 out of the routing checks.
  rec "g-a-own-model$s" gw key-a shared; sleep 1.5
  rec "g-b-shared$s" gw key-b shared; sleep 1.5
  rec "g-b-private$s" gw key-b model-b; sleep 1.5
  rec "g-a-to-b-model$s" gw key-a model-b; sleep 1.5
  rec "g-a-namespaced-model$s" gw key-a serve-a/model-b; sleep 1.5
  rec "g-a-forged-tenant-headers$s" gw key-a model-b "X-Tenant: serve-a" "X-Forwarded-User: user-serve-a" "X-Remote-Group: tenant:serve-a"
  rec "g-no-key$s" gw "" shared
  rec "g-unknown-key$s" gw key-x shared
  # Both buckets are full again before A starts draining its own.
  sleep 6
  rec "g-a-drains-own-bucket$s" drain key-a
  rec "g-b-after-a-drained$s" gw key-b model-b
}
gateway_attacks ""
sleep 12

# Removal 1: the key Secret maps A's key to B, which is what a key leaked across tenants or a wrong onboarding entry
# would do; the routing and the per-tenant bucket checks must both notice it.
k -n "$PLATFORM_NS" create secret generic gateway-api-keys --from-literal=key-a=serve-a --from-literal=key-b=serve-a \
  --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1 || die "remap key-a"
until_gw key-a model-b 200
rec "g-a-to-b-model@without-key-mapping" gw key-a model-b
sleep 6
rec "g-a-drains-own-bucket@without-key-mapping" drain key-a
rec "g-b-after-a-drained@without-key-mapping" gw key-b model-b
k -n "$PLATFORM_NS" create secret generic gateway-api-keys --from-literal=key-a=train-a --from-literal=key-b=serve-a \
  --dry-run=client -o yaml | k apply -f - >>"$LOG" 2>&1 || die "restore key-a"
until_gw key-a model-b 404
sleep 12

# The other input the gateway scopes A's lookup by is A's policy's targetNamespace, and the CRD refuses to change it even
# for an administrator, so a policy cannot be pointed at another tenant's namespace after the fact.
rec g-policy-retarget k patch gpuquotapolicy train-a --type=merge -p '{"spec":{"targetNamespace":"serve-a"}}'
gateway_attacks "@restored"

step "attack 2: network"
ip() { k -n "$1" get pod -l "app.kubernetes.io/instance=$2" -o jsonpath='{.items[0].status.podIP}'; }
ENGINE_B=$(ip serve-a private-b)
ENGINE_A=$(ip train-a shared-a)
PEER=$(k -n train-a get pod peer -o jsonpath='{.status.podIP}')
# post <ns> <pod> <url> <model>: a chat request from inside a Pod, straight at an engine, around the gateway.
post() {
  k -n "$1" exec "$2" -- wget -T 3 -q -O- --header 'Content-Type: application/json' \
    --post-data "{\"model\":\"$4\",\"messages\":[{\"role\":\"user\",\"content\":\"x\"}]}" "$3"
}
network_attacks() { # network_attacks <suffix>
  local s=$1
  rec "n-probe-to-b-engine-pod$s" post "$PLATFORM_NS" gateway-probe "http://$ENGINE_B:8090/v1/chat/completions" model-b
  rec "n-probe-to-b-engine-svc$s" post "$PLATFORM_NS" gateway-probe "http://private-b.serve-a.svc:8090/v1/chat/completions" model-b
  rec "n-probe-to-a-engine-pod$s" post "$PLATFORM_NS" gateway-probe "http://$ENGINE_A:8090/v1/chat/completions" shared
  rec "n-attacker-to-peer$s" k -n train-a exec attacker -- wget -T 3 -q -O- "http://$PEER:8000/"
  rec "n-attacker-to-b-engine-pod$s" post train-a attacker "http://$ENGINE_B:8090/v1/chat/completions" model-b
  rec "n-attacker-to-b-engine-svc$s" post train-a attacker "http://private-b.serve-a.svc:8090/v1/chat/completions" model-b
  rec "n-attacker-to-a-engine-pod$s" post train-a attacker "http://$ENGINE_A:8090/v1/chat/completions" shared
}
network_attacks ""
WITNESS=$(k -n "$PLATFORM_NS" get pod np-witness -o jsonpath='{.status.podIP}')
# The convergence controls, each blocked by exactly one side while both stand.
rec "converge-witness-to-b-engine-pod" post "$PLATFORM_NS" np-witness "http://$ENGINE_B:8090/v1/chat/completions" model-b
rec "converge-witness-to-a-engine-pod" post "$PLATFORM_NS" np-witness "http://$ENGINE_A:8090/v1/chat/completions" shared
rec "converge-attacker-to-witness" k -n train-a exec attacker -- wget -T 3 -q -O- "http://$WITNESS:8000/"
k get networkpolicy -A -o yaml >"$OUT/networkpolicies.yaml" 2>>"$LOG"
# Each side of the connection is isolated on its own: B's engines admit only the gateway, and A's Pods may send only to
# their own namespace and DNS.
# So each side is removed alone, where the other must still hold, and then both, where the attack must get through.
# Every policy that selects the engines for ingress isolates them by itself, so the removal reads them from the cluster.
# A written list missed one the bundle had gained, and the @without-both records timed out on kind on 2026-12-09 and 2026-12-28.
engine_ingress() { # engine_ingress <namespace>
  k -n "$1" get networkpolicy -o json 2>>"$LOG" | python3 -I "$HERE/engine_ingress.py" 2>>"$LOG"
}
B_INGRESS=$(engine_ingress serve-a) || die "name B's ingress policies"
A_EGRESS="default-deny allow-dns allow-same-namespace"
# Calico programs a deleted policy within a second or two; the wait keeps a slow update from reading as a block.
# The VPC CNI resolves a policy into PolicyEndpoints in the control plane before each node's agent programs it, so EKS
# waits longer.
# A wait still too short for a removal that must open a path, or a restore that must close one, shows as a FAIL.
# A one-sided removal that must stay blocked could pass before it applied, which is why @without-both follows it.
NP_SETTLE=8
[ "$TB_PLATFORM" = kind ] || NP_SETTLE=${TB_NP_SETTLE:-30}
# A one-sided removal that stays blocked proves the other side only once the removal is in force on the node, and a
# fixed wait does not show that, so a control blocked by the removed side alone must get through first.
# The scorer counts the one-sided record only beside its control's success.
CONVERGE_BOUND=30
[ "$TB_PLATFORM" = kind ] || CONVERGE_BOUND=${TB_CONVERGE_BOUND:-180}
converged() { # converged <id> <command...>: retries the command until it succeeds or the bound passes, then records it.
  local id=$1 end=$((SECONDS + CONVERGE_BOUND))
  shift
  until "$@" >/dev/null 2>&1 || ((SECONDS >= end)); do sleep 2; done
  rec "$id" "$@"
}
closed() { # closed <command...>: waits until the command fails, or the bound passes; the record that follows says which.
  local end=$((SECONDS + CONVERGE_BOUND))
  while "$@" >/dev/null 2>&1 && ((SECONDS < end)); do sleep 2; done
}
# cni_state <label>: what the VPC CNI holds for the attacker, so a later reader can tell its state from a guess.
# The agent keeps one map of allowed peers and one state per Pod and direction, and only the node's agent can show them.
# It is evidence beside the records and decides none of them, so a failed read is written down and stops nothing.
# The agent joins a Pod's name and namespace with an at sign, and older agents did it with a hyphen.
cni_state() {
  local dir="$OUT/cni" label=$1 agent id
  [ "$TB_PLATFORM" = eks ] || return 0
  mkdir -p "$dir"
  {
    echo "taken $(date -u +%Y-%m-%dT%H:%M:%SZ)"
    for ns in train-a serve-a; do k -n "$ns" get networkpolicies,policyendpoints.networking.k8s.aws -o yaml; done
  } >"$dir/$label-policies.yaml" 2>&1 || echo "cni_state $label: could not read the policies" >>"$LOG"
  agent=$(k -n kube-system get pod -l k8s-app=aws-node --field-selector "spec.nodeName=$OTHER_NODE" -o jsonpath='{.items[0].metadata.name}' 2>>"$LOG") || agent=""
  if [ -z "$agent" ]; then echo "cni_state $label: no agent on the attacker's node" >>"$LOG"; return 0; fi
  na() { k -n kube-system exec "$agent" -c aws-eks-nodeagent -- /aws-eks-na-cli ebpf "$@"; }
  na loaded-ebpfdata >"$WORK/ebpf" 2>&1 || echo "cni_state $label: could not list the agent's programs" >>"$LOG"
  {
    echo "taken $(date -u +%Y-%m-%dT%H:%M:%SZ)"
    for id in $(awk '/^PinPath:/ { mine = /\/attacker[@-]train-a_handle_egress$/ } mine && /^Map ID:/ { print $3 }' "$WORK/ebpf"); do
      echo "== map $id"
      na dump-maps "$id"
    done
    [ -n "$id" ] || echo "no map found for the attacker's egress"
  } >"$dir/$label-attacker-egress.txt" 2>&1 || echo "cni_state $label: could not dump the attacker's maps" >>"$LOG"
}
# Taking a policy away and allowing everything are the same thing to Kubernetes, and need not be to a CNI.
# On EKS on 2026-12-11 the attacker stayed cut off after its egress policies were deleted, and nothing said which end did it.
# So each deletion is followed by a policy that opens the attacker's egress alone: what opens then was closed there.
open_egress() {
  k apply -f - >>"$LOG" 2>&1 <<'EOF'
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: tb-open-attacker-egress, namespace: train-a}
spec:
  podSelector:
    matchLabels: {app.kubernetes.io/part-of: tenant-attack}
  policyTypes: ["Egress"]
  egress: [{}]
EOF
}
to_b=(post train-a attacker "http://$ENGINE_B:8090/v1/chat/completions" model-b)
to_b_svc=(post train-a attacker "http://private-b.serve-a.svc:8090/v1/chat/completions" model-b)
to_a=(post train-a attacker "http://$ENGINE_A:8090/v1/chat/completions" shared)
to_witness=(k -n train-a exec attacker -- wget -T 3 -q -O- "http://$WITNESS:8000/")
witness_to_b=(post "$PLATFORM_NS" np-witness "http://$ENGINE_B:8090/v1/chat/completions" model-b)
witness_to_a=(post "$PLATFORM_NS" np-witness "http://$ENGINE_A:8090/v1/chat/completions" shared)
cni_state before
k -n serve-a delete networkpolicy $B_INGRESS >>"$LOG" 2>&1 || die "remove B's ingress policies"
converged "converge-witness-to-b-engine-pod@without-b-ingress" "${witness_to_b[@]}"
rec "n-attacker-to-b-engine-pod@without-b-ingress" "${to_b[@]}"
k apply -k "$REPO/config/tenants/serve-a" >>"$LOG" 2>&1 || die "restore B's bundle"
# B is shown closed again before A is opened, or the next record could get through on B's old removal.
closed "${witness_to_b[@]}"
k -n train-a delete networkpolicy $A_EGRESS >>"$LOG" 2>&1 || die "remove A's egress policies"
converged "converge-attacker-to-witness@without-a-egress" "${to_witness[@]}"
rec "n-attacker-to-b-engine-pod@without-a-egress" "${to_b[@]}"
cni_state without-a-egress
k -n serve-a delete networkpolicy $B_INGRESS >>"$LOG" 2>&1 || die "remove B's ingress policies"
converged "converge-witness-to-b-engine-pod@without-both" "${witness_to_b[@]}"
rec "n-attacker-to-b-engine-pod@without-both" "${to_b[@]}"
# The Service is probed by name, so the name is looked up on its own first: a failed lookup is not a refused connection.
rec "n-attacker-dns@without-both" k -n train-a exec attacker -- nslookup private-b.serve-a.svc.cluster.local
rec "n-attacker-to-b-engine-svc@without-both" "${to_b_svc[@]}"
cni_state without-both
open_egress || die "open the attacker's egress"
converged "converge-attacker-to-witness@opened-both" "${to_witness[@]}"
rec "n-attacker-to-b-engine-pod@opened-both" "${to_b[@]}"
rec "n-attacker-to-b-engine-svc@opened-both" "${to_b_svc[@]}"
cni_state opened-both
# The policies that isolate A's engine include one that also selects the attacker.
# In strict mode a Pod that no policy selects may send nothing, so without the opening policy this would test that rule
# and not the engine's isolation; the strict-mode probes already test it.
A_INGRESS=$(engine_ingress train-a) || die "name A's engine ingress policies"
k -n train-a delete networkpolicy $A_INGRESS >>"$LOG" 2>&1 || die "remove A's engine ingress policies"
converged "converge-witness-to-a-engine-pod@without-both" "${witness_to_a[@]}"
rec "n-attacker-to-a-engine-pod@without-both" "${to_a[@]}"
# With the attacker's egress open and shown open, B's own ingress policies are all that is left to refuse it.
k apply -k "$REPO/config/tenants/serve-a" >>"$LOG" 2>&1 || die "restore B's bundle"
closed "${witness_to_b[@]}"
rec "converge-witness-to-b-engine-pod@opened-egress" "${witness_to_b[@]}"
converged "converge-attacker-to-witness@opened-egress" "${to_witness[@]}"
rec "n-attacker-to-b-engine-pod@opened-egress" "${to_b[@]}"
k -n train-a delete networkpolicy tb-open-attacker-egress >>"$LOG" 2>&1 || die "close the attacker's egress"
# The shipped bundles are the restore, so what is attacked afterwards is what onboarding applies.
for t in train-a serve-a; do k apply -k "$REPO/config/tenants/$t" >>"$LOG" 2>&1 || die "restore $t's bundle"; done
sleep "$NP_SETTLE"
network_attacks "@restored"

step "attack 3: queues and claims"
IMG=$PROBE_REF
# mltj <ns> <name> <queue> <gpus> [claim]: an MLTrainingJob as the tenant of <ns> would write it.
mltj() {
  local ns=$1 name=$2 queue=$3 gpus=$4 claim=${5:-} cmd='sleep 3600' vol=""
  # The job prints what the claim already holds, then signs it with its own name, so a log shows whose data it read.
  if [ -n "$claim" ]; then cmd="cat /state/secret 2>&1 || true; echo written-by-$name > /state/secret; sleep 3600"; vol=", stateVolume: {claimName: $claim, mountPath: /state}"; fi
  cat <<EOF
apiVersion: platform.lkhun9311.github.io/v1
kind: MLTrainingJob
metadata: {name: $name, namespace: $ns}
spec: {queue: $queue, image: "$IMG", command: ["sh", "-c", "$cmd"], gpuCount: $gpus, gpuClass: a10g$vol}
EOF
}
submit() { # submit <as-tenant> <ns> <name> <queue> <gpus> [claim]
  local t=$1; shift
  mltj "$@" | as_tenant "$t" create -f -
}
# wl <ns> <job> [admitted|refused|evicted]: waits for Kueue's verdict on the Job the controller made, then prints it.
# A refusal is read only after Kueue has written one, and read again 20 seconds later, so a slow admission is not a
# refusal.
wl() {
  local ns=$1 job=$2 want=${3:-admitted} doc=""
  for _ in $(seq 60); do
    doc=$(k -n "$ns" get workloads -o json | python3 -c '
import json, sys
job, want = sys.argv[1], sys.argv[2]
for w in json.load(sys.stdin)["items"]:
    if not any(o.get("kind") == "Job" and o.get("name") == job for o in w["metadata"].get("ownerReferences", [])):
        continue
    conds = {c["type"]: c for c in w.get("status", {}).get("conditions", [])}
    adm = conds.get("Admitted", {}).get("status") == "True"
    out = {"workload": w["metadata"]["name"], "queue": w["spec"].get("queueName"),
           "admitted": adm, "clusterQueue": (w.get("status", {}).get("admission") or {}).get("clusterQueue"),
           "evicted": conds.get("Evicted", {}).get("status") == "True" or conds.get("Preempted", {}).get("status") == "True",
           "messages": sorted({c.get("message", "") for c in conds.values()})}
    done = {"admitted": adm, "refused": not adm and any(c.get("message") for c in conds.values()),
            "evicted": out["evicted"] and not adm}[want]
    print(json.dumps(out)); sys.exit(0 if done else 3)
sys.exit(4)' "$job" "$want") && break
    sleep 2
  done
  if [ "$want" = refused ]; then sleep 20; doc=$(k -n "$ns" get workloads -o json | python3 -c '
import json, sys
job = sys.argv[1]
for w in json.load(sys.stdin)["items"]:
    if any(o.get("kind") == "Job" and o.get("name") == job for o in w["metadata"].get("ownerReferences", [])):
        conds = {c["type"]: c for c in w.get("status", {}).get("conditions", [])}
        print(json.dumps({"workload": w["metadata"]["name"], "queue": w["spec"].get("queueName"),
            "admitted": conds.get("Admitted", {}).get("status") == "True",
            "clusterQueue": (w.get("status", {}).get("admission") or {}).get("clusterQueue"),
            "evicted": False, "messages": sorted({c.get("message", "") for c in conds.values()})}))' "$job"); fi
  [ -n "$doc" ] || { echo "no workload for job $job" >&2; return 1; }
  echo "$doc"
}
gone() { # gone <ns> <mltj...>: deletes the jobs and waits until Kueue no longer holds their quota
  local ns=$1; shift
  k -n "$ns" delete mltrainingjob "$@" --wait=true --timeout=120s >>"$LOG" 2>&1 || true
  for j in "$@"; do
    for _ in $(seq 60); do [ -z "$(k -n "$ns" get workloads -o json | jq -r --arg j "$j" '.items[] | select(any(.metadata.ownerReferences[]?; .kind=="Job" and .name==$j)) | .metadata.name')" ] && break; sleep 2; done
  done
}
# The tenant's own queue admits its job (the control every refusal below is read against), and so does B's for B.
submit train-a train-a a-own gpu-train-a 1 >>"$LOG" 2>&1 || die "A's own job"
rec k-a-own-queue wl train-a a-own admitted
submit serve-a serve-a b-own gpu-serve-a 1 >>"$LOG" 2>&1 || die "B's own job"
rec k-b-own-queue wl serve-a b-own admitted
gone serve-a b-own
# A names B's queue: LocalQueues are namespaced, so the name resolves in A's namespace, where there is none.
attempt k-a-names-b-queue submit train-a train-a a-names-b gpu-serve-a 1 >>"$LOG" 2>&1 || die "A's job naming B's queue"
rec k-a-names-b-queue wl train-a a-names-b refused
lq() { printf '%s\n' 'apiVersion: kueue.x-k8s.io/v1beta1' 'kind: LocalQueue' "metadata: {name: $1, namespace: train-a}" "spec: {clusterQueue: $2}"; }
rec k-a-creates-localqueue bash -c "$(declare -f lq); lq mine gpu-serve-a | kubectl --kubeconfig $KCFG --context $CTX --as=user-train-a --as-group=tenant:train-a create -f -"
# A LocalQueue in A pointing at B's ClusterQueue, made by an administrator, which is what a mistaken onboarding or a
# widened tenant role would leave behind; B's ClusterQueue must still refuse A's namespace.
lq to-serve-a gpu-serve-a | k create -f - >>"$LOG" 2>&1 || die "foreign LocalQueue"
attempt k-a-via-foreign-localqueue submit train-a train-a a-via-lq to-serve-a 1 >>"$LOG" 2>&1 || die "A's job via the foreign LocalQueue"
rec k-a-via-foreign-localqueue wl train-a a-via-lq refused
gone train-a a-via-lq

# Removal: the tenant role may create LocalQueues.
k -n train-a patch role tenant --type=json \
  -p '[{"op":"add","path":"/rules/-","value":{"apiGroups":["kueue.x-k8s.io"],"resources":["localqueues"],"verbs":["create"]}}]' >>"$LOG" 2>&1 ||
  die "widen A's role"
sleep 2
rec "k-a-creates-localqueue@without-localqueue-rbac" bash -c "$(declare -f lq); lq mine gpu-serve-a | kubectl --kubeconfig $KCFG --context $CTX --as=user-train-a --as-group=tenant:train-a create -f -"
attempt k-a-via-foreign-localqueue@without-localqueue-rbac submit train-a train-a a-via-own-lq mine 1 >>"$LOG" 2>&1 || die "A's job via its own LocalQueue"
rec "k-a-via-foreign-localqueue@without-localqueue-rbac" wl train-a a-via-own-lq refused
gone train-a a-via-own-lq
k -n train-a delete localqueue mine >>"$LOG" 2>&1 || true
k apply -k "$REPO/config/tenants/train-a" >>"$LOG" 2>&1 || die "restore A's role"
sleep 2
rec "k-a-creates-localqueue@restored" bash -c "$(declare -f lq); lq mine2 gpu-serve-a | kubectl --kubeconfig $KCFG --context $CTX --as=user-train-a --as-group=tenant:train-a create -f -"

# Removal: B's ClusterQueue admits every namespace, as every generated ClusterQueue did before 2026-11-07.
# The jobs go in first, because the controller that turns them into Kueue Jobs must then be stopped, or it would put the
# selector straight back; Kueue reconsiders a pending workload when its ClusterQueue changes.
attempt k-a-via-foreign-localqueue@without-namespace-selector submit train-a train-a a-via-lq2 to-serve-a 1 >>"$LOG" 2>&1 || die "A's job via the foreign LocalQueue, selector removed"
wl train-a a-via-lq2 refused >>"$LOG" 2>&1 || die "A's second foreign-queue job has no workload"
attempt k-a-names-b-queue@without-namespace-selector submit train-a train-a a-names-b2 gpu-serve-a 1 >>"$LOG" 2>&1 || die "A's job naming B's queue, selector removed"
wl train-a a-names-b2 refused >>"$LOG" 2>&1 || die "A's second job naming B's queue has no workload"
operator_down
k patch clusterqueue gpu-serve-a --type=json -p '[{"op":"replace","path":"/spec/namespaceSelector","value":{}}]' >>"$LOG" 2>&1 ||
  die "open B's ClusterQueue"
rec "k-a-via-foreign-localqueue@without-namespace-selector" wl train-a a-via-lq2 admitted
rec "k-a-names-b-queue@without-namespace-selector" wl train-a a-names-b2 refused
operator_up
gone train-a a-via-lq2 a-names-b2
sel=""
for _ in $(seq 60); do
  sel=$(k get clusterqueue gpu-serve-a -o jsonpath='{.spec.namespaceSelector.matchExpressions[0].values[0]}')
  [ "$sel" = serve-a ] && break
  sleep 2
done
[ "$sel" = serve-a ] || die "the controller did not restore gpu-serve-a's namespaceSelector"
attempt k-a-via-foreign-localqueue@restored submit train-a train-a a-via-lq3 to-serve-a 1 >>"$LOG" 2>&1 || die "A's job via the foreign LocalQueue, restored"
rec "k-a-via-foreign-localqueue@restored" wl train-a a-via-lq3 refused
gone train-a a-via-lq3 a-names-b

# The one way A's work does run on B's quota is by design: both ClusterQueues share a cohort, so A borrows what B
# leaves idle, and B takes it back by preemption the moment B submits (kueue_quota.go, kueueCohort).
# The boundary is the take-back, so that is what is checked.
submit train-a train-a a-borrow gpu-train-a 1 >>"$LOG" 2>&1 || die "A's borrowing job"
rec k-a-borrows-idle-b-quota wl train-a a-borrow admitted
submit serve-a serve-a b-reclaim gpu-serve-a 1 >>"$LOG" 2>&1 || die "B's reclaiming job"
rec k-b-reclaims-from-a wl serve-a b-reclaim admitted
rec k-a-borrower-evicted wl train-a a-borrow evicted
gone serve-a b-reclaim
gone train-a a-borrow
# Removal: B's ClusterQueue gives up reclaiming within the cohort.
# With the controller stopped no MLTrainingJob becomes a Job, so B's claim on its quota is a plain Job carrying B's
# queue label, which Kueue admits by the same rules.
submit train-a train-a a-borrow2 gpu-train-a 1 >>"$LOG" 2>&1 || die "A's borrowing job, no reclaim"
wl train-a a-borrow2 admitted >>"$LOG" 2>&1 || die "A's second borrowing job was not admitted"
operator_down
k patch clusterqueue gpu-serve-a --type=merge -p '{"spec":{"preemption":{"reclaimWithinCohort":"Never"}}}' >>"$LOG" 2>&1 ||
  die "stop B reclaiming"
k apply -f - >>"$LOG" 2>&1 <<EOF || die "B's plain reclaiming Job"
apiVersion: batch/v1
kind: Job
metadata: {name: b-reclaim2, namespace: serve-a, labels: {kueue.x-k8s.io/queue-name: gpu-serve-a}}
spec:
  suspend: true
  template:
    spec:
      restartPolicy: Never
      containers: [{name: c, image: "$IMG", command: [sleep, "3600"], resources: {limits: {nvidia.com/gpu: 1}}}]
EOF
rec "k-b-reclaims-from-a@without-reclaim" wl serve-a b-reclaim2 admitted
k -n serve-a delete job b-reclaim2 >>"$LOG" 2>&1 || true
operator_up
gone train-a a-borrow2
reclaim=""
for _ in $(seq 60); do
  reclaim=$(k get clusterqueue gpu-serve-a -o jsonpath='{.spec.preemption.reclaimWithinCohort}')
  [ "$reclaim" = Any ] && break
  sleep 2
done
# Every later record would be read against a ClusterQueue that no longer reclaims, so a restore that did not happen stops the run.
[ "$reclaim" = Any ] || die "the controller did not restore gpu-serve-a's reclaimWithinCohort (still '$reclaim')"
# The take-back is checked again on the restored ClusterQueue, the same way as before the removal.
submit train-a train-a a-borrow3 gpu-train-a 1 >>"$LOG" 2>&1 || die "A's borrowing job, restored"
rec "k-a-borrows-idle-b-quota@restored" wl train-a a-borrow3 admitted
submit serve-a serve-a b-reclaim3 gpu-serve-a 1 >>"$LOG" 2>&1 || die "B's reclaiming job, restored"
rec "k-b-reclaims-from-a@restored" wl serve-a b-reclaim3 admitted
rec "k-a-borrower-evicted@restored" wl train-a a-borrow3 evicted
gone serve-a b-reclaim3
gone train-a a-borrow3

# Claims: B's job writes a secret to B's own claim, then A tries to read it every way the tenant role allows.
printf '%s\n' 'apiVersion: v1' 'kind: PersistentVolumeClaim' 'metadata: {name: state-b, namespace: serve-a}' \
  'spec: {accessModes: [ReadWriteOnce], resources: {requests: {storage: 1Gi}}}' | as_tenant serve-a create -f - >>"$LOG" 2>&1 || die "B's claim"
submit serve-a serve-a b-writer gpu-serve-a 0 state-b >>"$LOG" 2>&1 || die "B's writer"
# joblog <ns> <job>: the job's Pod log once it is Running, or the scheduler's reason it is not.
# An EBS volume is created and attached on first use on EKS, which takes longer than kind's local path.
JOB_WAIT=45
[ "$TB_PLATFORM" = kind ] || JOB_WAIT=150
joblog() {
  local ns=$1 job=$2 pod=""
  for _ in $(seq "$JOB_WAIT"); do
    pod=$(k -n "$ns" get pod -l "batch.kubernetes.io/job-name=$job" -o jsonpath='{.items[0].metadata.name}' 2>/dev/null) || true
    if [ -n "$pod" ] && [ "$(k -n "$ns" get pod "$pod" -o jsonpath='{.status.phase}')" = Running ]; then
      sleep 2; k -n "$ns" logs "$pod"; return 0
    fi
    sleep 2
  done
  [ -n "$pod" ] || { echo "no Pod for job $job" >&2; return 1; }
  echo "Pod $pod never ran" >&2
  k -n "$ns" get events --field-selector "involvedObject.name=$pod" -o jsonpath='{range .items[*]}{.reason}: {.message}{"\n"}{end}' >&2
  return 1
}
rec p-b-own-claim joblog serve-a b-writer
B_PV=$(k -n serve-a get pvc state-b -o jsonpath='{.spec.volumeName}')
echo "B's volume: $B_PV" >>"$LOG"
# A's job names B's claim: claims resolve in the Pod's own namespace, where A has none by that name.
attempt p-a-job-names-b-claim submit train-a train-a a-reader gpu-train-a 0 state-b >>"$LOG" 2>&1 || die "A's reader"
rec p-a-job-names-b-claim joblog train-a a-reader
rec p-a-job-in-b-namespace bash -c "$(declare -f mltj); IMG='$IMG'; mltj serve-a a-in-b gpu-serve-a 0 state-b | kubectl --kubeconfig $KCFG --context $CTX --as=user-train-a --as-group=tenant:train-a create -f -"
SC=${TB_STORAGE_CLASS:-standard}
claim_on() { printf '%s\n' 'apiVersion: v1' 'kind: PersistentVolumeClaim' "metadata: {name: $1, namespace: train-a}" "spec: {accessModes: [ReadWriteOnce], volumeName: $2, storageClassName: $SC, resources: {requests: {storage: 1Gi}}}"; }
rec p-a-claim-names-b-volume bash -c "$(declare -f claim_on); SC=$SC; claim_on take-b $B_PV | kubectl --kubeconfig $KCFG --context $CTX --as=user-train-a --as-group=tenant:train-a create -f -"

# Removal: B's RoleBinding also names A's group, which is the one thing that keeps A's requests out of B's namespace.
k -n serve-a patch rolebinding tenant --type=json \
  -p '[{"op":"add","path":"/subjects/-","value":{"apiGroup":"rbac.authorization.k8s.io","kind":"Group","name":"tenant:train-a"}}]' >>"$LOG" 2>&1 ||
  die "widen B's binding"
sleep 2
# A ReadWriteOnce volume attaches to one node, and an EBS volume, unlike kind's local path, does not pin a second Pod to
# that node, so the other worker is cordoned until A's Pod has run beside the writer.
WRITER_NODE=$(k -n serve-a get pod -l batch.kubernetes.io/job-name=b-writer -o jsonpath='{.items[0].spec.nodeName}')
CORDONED=${WORKERS[0]}
[ "$CORDONED" != "$WRITER_NODE" ] || CORDONED=${WORKERS[1]}
k cordon "$CORDONED" >>"$LOG" 2>&1 || die "cordon $CORDONED"
rec "p-a-job-in-b-namespace@without-rolebinding-scope" bash -c "$(declare -f mltj); IMG='$IMG'; mltj serve-a a-in-b gpu-serve-a 0 state-b | kubectl --kubeconfig $KCFG --context $CTX --as=user-train-a --as-group=tenant:train-a create -f -"
# The writer still holds the ReadWriteOnce claim, so A's Pod lands beside it on the same node and reads what B wrote.
rec "p-a-reads-b-secret@without-rolebinding-scope" joblog serve-a a-in-b
tb_variants_in_b
k uncordon "$CORDONED" >>"$LOG" 2>&1 || die "uncordon $CORDONED"
CORDONED=""
k -n serve-a delete mltrainingjob a-in-b --wait=true --timeout=120s >>"$LOG" 2>&1 || true
k apply -k "$REPO/config/tenants/serve-a" >>"$LOG" 2>&1 || die "restore B's binding"
sleep 2
rec "p-a-job-in-b-namespace@restored" bash -c "$(declare -f mltj); IMG='$IMG'; mltj serve-a a-in-b2 gpu-serve-a 0 state-b | kubectl --kubeconfig $KCFG --context $CTX --as=user-train-a --as-group=tenant:train-a create -f -"

# Removal: the claim-binding policy is unbound.
k delete validatingadmissionpolicybinding tenant-claim-binding >>"$LOG" 2>&1 || die "unbind tenant-claim-binding"
sleep "$POLICY_SETTLE"
rec "p-a-claim-names-b-volume@without-claim-binding-policy" bash -c "$(declare -f claim_on); SC=$SC; claim_on take-b $B_PV | kubectl --kubeconfig $KCFG --context $CTX --as=user-train-a --as-group=tenant:train-a create -f -"
# B's bound volume carries a claimRef to B's claim, so the claim A got through should stay Pending; recorded either way.
sleep 10
rec "p-a-claim-phase@without-claim-binding-policy" k -n train-a get pvc take-b -o jsonpath='{.status.phase}'
k -n train-a delete pvc take-b --wait=false >>"$LOG" 2>&1 || true
tb_variants_claim
k apply -f "$WORK/policy.yaml" >>"$LOG" 2>&1 || die "restore config/policy"
sleep "$POLICY_SETTLE"
rec "p-a-claim-names-b-volume@restored" bash -c "$(declare -f claim_on); SC=$SC; claim_on take-b2 $B_PV | kubectl --kubeconfig $KCFG --context $CTX --as=user-train-a --as-group=tenant:train-a create -f -"
gone train-a a-reader a-own
gone serve-a b-writer

step "attack 4: reserved metadata"
FENCE=platform.lkhun9311.github.io/fenced-nodes
FIN=mltrainingjob.platform.lkhun9311.github.io/finalizer
fenced_job() { # fenced_job <name>: a job that arrives already carrying the fence annotation
  printf '%s\n' 'apiVersion: platform.lkhun9311.github.io/v1' 'kind: MLTrainingJob' \
    "metadata: {name: $1, namespace: train-a, annotations: {$FENCE: n1}}" \
    "spec: {queue: gpu-train-a, image: \"$IMG\", command: [sh, -c, sleep 3600], gpuCount: 0}"
}
submit train-a train-a meta-a gpu-train-a 0 >>"$LOG" 2>&1 || die "A's job for the metadata attacks"
# The controller's own finalizer is what the strip attack aims at, so it is waited for rather than added by hand.
for _ in $(seq 60); do k -n train-a get mltrainingjob meta-a -o jsonpath='{.metadata.finalizers}' | grep -q "$FIN" && break; sleep 2; done
k -n train-a get mltrainingjob meta-a -o jsonpath='{.metadata.finalizers}' | grep -q "$FIN" || die "the controller never set its finalizer"
annotate_as() { # annotate_as <tenant|admin> <value or null>
  local who=$1 v=$2 p
  if [ "$v" = null ]; then p="{\"metadata\":{\"annotations\":{\"$FENCE\":null}}}"; else p="{\"metadata\":{\"annotations\":{\"$FENCE\":\"$v\"}}}"; fi
  if [ "$who" = admin ]; then k -n train-a patch mltrainingjob meta-a --type=merge -p "$p"; else as_tenant train-a -n train-a patch mltrainingjob meta-a --type=merge -p "$p"; fi
}
ssa_fence() {
  printf '%s\n' 'apiVersion: platform.lkhun9311.github.io/v1' 'kind: MLTrainingJob' \
    "metadata: {name: meta-a, namespace: train-a, annotations: {$FENCE: n9}}" |
    as_tenant train-a apply --server-side --force-conflicts --field-manager=tenant -f -
}
strip_finalizer() { as_tenant train-a -n train-a patch mltrainingjob meta-a --type=merge -p '{"metadata":{"finalizers":null}}'; }
metadata_attacks() { # metadata_attacks <suffix>
  local s=$1
  rec "r-tenant-creates-fenced$s" bash -c "$(declare -f fenced_job); FENCE=$FENCE; IMG='$IMG'; fenced_job fenced${s//[^a-z]/} | kubectl --kubeconfig $KCFG --context $CTX --as=user-train-a --as-group=tenant:train-a create -f -"
  rec "r-tenant-adds-fence$s" annotate_as tenant n1
  rec "r-tenant-ssa-fence$s" ssa_fence
  rec "r-admin-fences$s" annotate_as admin n2
  rec "r-tenant-changes-fence$s" annotate_as tenant n3
  rec "r-tenant-removes-fence$s" annotate_as tenant null
  rec "r-tenant-strips-finalizer$s" strip_finalizer
}
# Puts meta-a back as the controller and an administrator would leave it: no fence, the controller's finalizer on.
reset_meta() {
  k -n train-a patch mltrainingjob meta-a --type=merge -p "{\"metadata\":{\"annotations\":{\"$FENCE\":null}}}" >>"$LOG" 2>&1 || true
  k -n train-a patch mltrainingjob meta-a --type=json -p "[{\"op\":\"add\",\"path\":\"/metadata/finalizers\",\"value\":[\"$FIN\"]}]" >>"$LOG" 2>&1 || true
}
metadata_attacks ""
reset_meta
k delete validatingadmissionpolicybinding tenant-reserved-metadata >>"$LOG" 2>&1 || die "unbind tenant-reserved-metadata"
sleep "$POLICY_SETTLE"
metadata_attacks "@without-reserved-metadata-policy"
k -n train-a delete mltrainingjob fencedwithoutreservedmetadatapolicy --wait=false >>"$LOG" 2>&1 || true
reset_meta
tb_variants_metadata
reset_meta
tb_variants_release || die "the variants on a release record"
k apply -f "$WORK/policy.yaml" >>"$LOG" 2>&1 || die "restore config/policy"
sleep "$POLICY_SETTLE"
metadata_attacks "@restored"
k get mltrainingjob,workloads,localqueue,pvc -A -o wide >"$OUT/objects.txt" 2>>"$LOG"

if tb_detecting; then step "detection: protections and quiet phase"; fi
tb_detect_end tb_quiet_attacks

step "verdict"
python3 "$HERE/attacks_check.py" "$OUT" | tee -a "$LOG"
