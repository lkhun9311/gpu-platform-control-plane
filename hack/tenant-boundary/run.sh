#!/usr/bin/env bash
# The tenant boundary on a throwaway kind cluster with an enforcing CNI, free.
#
#   hack/tenant-boundary/run.sh <out-dir>            # builds kind-tenantlab, runs every check, deletes the cluster
#   KEEP=1 hack/tenant-boundary/run.sh <out-dir>     # leaves the cluster for inspection
#   CPUSET=16-31 hack/tenant-boundary/run.sh <out-dir> # confines the kind nodes to those CPUs
#   TB_PLATFORM=eks TB_CONTEXT=ctx TB_CONFIRM_CONTEXT=ctx TB_ADDON_JSON=file hack/tenant-boundary/run.sh <out-dir>
#                                                    # an existing EKS cluster made for the run (platform.sh)
#
# It records what happened in <out-dir>/results.jsonl and the run's facts in <out-dir>/run.json, and scores them
# with check.py into <out-dir>/verdict.json; check.py holds what each check must observe, not this script.
# The design and the check list: docs/superpowers/specs/2026-11-07-tenant-boundary-design.md, "Proof".
set -euo pipefail
# Clusters are created and deleted through kind-owned, so a cluster this run did not create is never deleted.
# shellcheck source=hack/lib/kind-owned.sh
. "$(dirname "$0")/../lib/kind-owned.sh" || exit 2
# shellcheck source=hack/tenant-boundary/platform.sh
. "$(dirname "$0")/platform.sh" || exit 2
# shellcheck source=hack/tenant-boundary/detect/detect.sh
. "$(dirname "$0")/detect/detect.sh" || exit 2
tb_detect_preflight || exit 2
HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../.." && pwd)"
[ $# -eq 1 ] || { echo "usage: $0 <out-dir>" >&2; exit 2; }
OUT=$1
CLUSTER=tenantlab
CTX=kind-$CLUSTER
case "$TB_PLATFORM" in
  kind) ;;
  eks) tb_eks_preflight || exit 2; CTX=$TB_CONTEXT ;;
  *) echo "refuse: TB_PLATFORM=$TB_PLATFORM is neither kind nor eks" >&2; exit 2 ;;
esac
NODE_IMAGE=kindest/node:v1.37.0@sha256:a1ed56cfb0e7b93589bdf97c8cd566405a265939e3620fc4f5de89adff580ae5
# NetworkPolicy is enforced by the CNI, and kindnet's enforcement is not what EKS runs, so the proof runs Calico at
# a pinned manifest; the hash is of the file as fetched on 2026-11-07.
CALICO_VERSION=v3.33.0
CALICO_SHA256=2de8f47595fb9c41b3f47d7b767a1f8e72ecf84057af834738ff12689a234da5
PROBE_DIGEST=sha256:bdf57e528e45e4433820e045b29b4597825a1c9e38353532d90a01445013f82e
PLATFORM_NS=gpu-platform-control-plane-system
KUSTOMIZE=${KUSTOMIZE:-$REPO/bin/kustomize}
[ -x "$KUSTOMIZE" ] || KUSTOMIZE=$(command -v kustomize) || { echo "refuse: no kustomize" >&2; exit 2; }

# The cluster is this script's own: it refuses one it did not create rather than run checks on someone's state.
# On EKS the cluster is the session's, so what must not exist yet is every namespace and policy this run creates.
if [ "$TB_PLATFORM" = kind ] && kind get clusters | grep -qx "$CLUSTER"; then
  echo "refuse: a kind cluster named $CLUSTER already exists; delete it (kind delete cluster --name $CLUSTER) first" >&2
  exit 2
fi
k() { kubectl --context "$CTX" "$@"; }
# Everything the run deletes on exit is refused here if it already exists, so the exit deletes only what the run made.
# The platform namespace is among them: the session clears it before the lab, and the lab's gateway stand-in lives there.
if [ "$TB_PLATFORM" = eks ]; then
  for n in train-a serve-a monitoring tb-strict-open tb-strict-bare "$PLATFORM_NS"; do
    tb_absent namespace "$n" || exit 2
  done
  # Without the CRD no policy can exist, and the run applies the CRD itself.
  if ! tb_absent crd gpuquotapolicies.platform.lkhun9311.github.io 2>/dev/null; then
    tb_absent gpuquotapolicy train-a || exit 2
  fi
fi
mkdir -p "$OUT"
[ -z "$(ls -A "$OUT")" ] || { echo "refuse: $OUT is not empty" >&2; exit 2; }
OUT=$(cd "$OUT" && pwd)
LOG=$OUT/run.log
WORK=$(mktemp -d)
CREATED_NS=()
cleanup() {
  tb_detect_stop
  rm -rf "$WORK"
  [ "${KEEP:-0}" != 1 ] || return 0
  if [ "$TB_PLATFORM" = kind ]; then
    ko_delete "$CLUSTER" "$KO_MARK" >>"$LOG" 2>&1 || echo "warn: deleting $CLUSTER failed; see $LOG" >&2
    return 0
  fi
  # On EKS only what this run made goes, and the session waits for the namespaces before the next suite starts.
  # The preflight found none of these, so whatever carries their names now is the run's own.
  kubectl --context "$CTX" delete gpuquotapolicy train-a --ignore-not-found >>"$LOG" 2>&1 || true
  [ "${#CREATED_NS[@]}" = 0 ] || tb_delete_own "${CREATED_NS[@]}"
}
trap cleanup EXIT

# A tenant's request, made as a user of the group the bundle binds, the way the authenticator would present them.
as_tenant() { local t=$1; shift; kubectl --context "$CTX" --as="user-$t" --as-group="tenant:$t" "$@"; }
die() { echo "run: $*; see $LOG" >&2; tail -20 "$LOG" >&2; exit 1; }

# rec <id> <command...>: runs the command, keeps its exit status and both streams, and never stops the run, because
# a check that fails is a result to record, not an error.
rec() {
  local id=$1; shift
  local rc=0
  tb_mark "$id"
  "$@" >"$WORK/out" 2>"$WORK/err" || rc=$?
  tb_mark_end "$id"
  python3 - "$id" "$rc" "$WORK/out" "$WORK/err" >>"$OUT/results.jsonl" <<'EOF'
import json, sys
id_, rc, out, err = sys.argv[1], int(sys.argv[2]), sys.argv[3], sys.argv[4]
print(json.dumps({"id": id_, "exit": rc, "stdout": open(out).read(), "stderr": open(err).read()}))
EOF
  echo "$id exit=$rc" >>"$LOG"
}

dirty=$(git -C "$REPO" status --porcelain -- config hack/tenant hack/tenant-boundary internal | wc -l)
python3 - "$OUT/run.json" <<EOF
import json, sys
json.dump({
  "started": "$(date -u +%Y-%m-%dT%H:%M:%SZ)",
  "git_head": "$(git -C "$REPO" rev-parse HEAD)",
  "dirty_paths": $dirty,
  "platform": "$TB_PLATFORM",
  "cluster": "$([ "$TB_PLATFORM" = kind ] && echo "$CLUSTER" || echo "$CTX")",
  "probe_image": "busybox:1.37.0",
  "probe_digest": "$PROBE_DIGEST",
  "kubectl": "$(kubectl version --client | head -1)",
}, open(sys.argv[1], "w"), indent=2)
EOF
if [ "$TB_PLATFORM" = kind ]; then
  python3 - "$OUT/run.json" <<EOF
import json, sys
r = json.load(open(sys.argv[1]))
r.update({"node_image": "$NODE_IMAGE", "cni": "calico", "calico_version": "$CALICO_VERSION",
          "calico_manifest_sha256": "$CALICO_SHA256", "kind": "$(kind version)"})
json.dump(r, open(sys.argv[1], "w"), indent=2)
EOF
else
  python3 - "$OUT/run.json" <<'EOF'
import json, sys
r = json.load(open(sys.argv[1]))
r["cni"] = "aws-vpc-cni"
json.dump(r, open(sys.argv[1], "w"), indent=2)
EOF
fi

tb_detect_init lab || die "prepare the detection run"

echo "== cluster" | tee -a "$LOG"
if [ "$TB_PLATFORM" = kind ]; then
cat >"$WORK/kind.yaml" <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
networking:
  disableDefaultCNI: true
  podSubnet: 192.168.0.0/16
nodes:
  - role: control-plane
  - role: worker
  - role: worker
EOF
tb_detect_kind_config "$WORK/kind.yaml" >>"$LOG" 2>&1 || die "add the audit log to the kind configuration"
ko_create "$CLUSTER" "$KO_MARK" --image "$NODE_IMAGE" --config "$WORK/kind.yaml" >>"$LOG" 2>&1 || die "kind create"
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
fi
# The two workers every Pod is pinned to, by their real names, so the same layout runs on kind and on EKS.
mapfile -t WORKERS < <(tb_workers 2>>"$LOG")
[ "${#WORKERS[@]}" = 2 ] || die "the cluster does not have exactly two Ready, schedulable workers"
WORKER_A=${WORKERS[0]} WORKER_B=${WORKERS[1]}
tb_node_facts "$WORK/nodes.json" "$WORKER_A" "$WORKER_B" 2>>"$LOG" || die "read the workers"
tb_record "$OUT/run.json" node_facts "$WORK/nodes.json" || die "record the workers"
printf '["%s", "%s"]\n' "$WORKER_A" "$WORKER_B" >"$WORK/workers.json"
tb_record "$OUT/run.json" workers "$WORK/workers.json" || die "record the workers"
if [ "$TB_PLATFORM" = eks ]; then
  tb_eks_cni_facts "$WORK/cni.json" "$OUT" 2>>"$LOG" || die "read the VPC CNI"
  tb_record "$OUT/run.json" cni_facts "$WORK/cni.json" || die "record the VPC CNI"
  # CoreDNS lives here, and strict mode cuts off a Pod no policy admits.
  tb_enrol kube-system || die "enrol kube-system"
fi
# The nodes pull the probe by digest: `kind load` of a multi-platform image fails on the attestation manifests a
# local save carries, and a digest is the pin either way.
PROBE_REF=busybox@$PROBE_DIGEST

echo "== platform" | tee -a "$LOG"
k apply --server-side -f "$REPO/config/crd/bases" >>"$LOG" 2>&1 || die "platform CRDs"
k apply --server-side -f "$REPO/config/kueue-crds" >>"$LOG" 2>&1 || die "kueue CRDs"
"$KUSTOMIZE" build "$REPO/config/policy" >"$WORK/policy.yaml" 2>>"$LOG" || die "render config/policy"
k apply -f "$WORK/policy.yaml" >>"$LOG" 2>&1 || die "apply config/policy"
# The platform namespace comes from the shipped overlay, so the label the tenant policies trust is the one that
# ships, not one this script adds.
"$KUSTOMIZE" build "$REPO/config/default" >"$WORK/default.yaml" 2>>"$LOG" || die "render config/default"
python3 - "$WORK/default.yaml" >"$WORK/platform-ns.yaml" <<'EOF' || die "select the platform Namespace"
import sys, yaml
docs = [d for d in yaml.safe_load_all(open(sys.argv[1])) if d and d.get("kind") == "Namespace"]
assert len(docs) == 1, f"expected one Namespace in config/default, got {len(docs)}"
print(yaml.safe_dump(docs[0]))
EOF
tb_own_ns "$PLATFORM_NS" || die "platform namespace"
k apply -f "$WORK/platform-ns.yaml" >>"$LOG" 2>&1 || die "platform namespace"
# Where Prometheus runs is the operator's choice; labelling it is the onboarding step the bundle relies on.
tb_own_ns monitoring || die "monitoring namespace"
k label namespace monitoring platform.lkhun9311.github.io/role=monitoring >>"$LOG" 2>&1 || die "label monitoring"
# Calico leaves these two without policies, so they are enrolled on EKS before any Pod starts in them.
if [ "$TB_PLATFORM" = eks ]; then tb_enrol "$PLATFORM_NS" monitoring || die "enrol the platform and monitoring namespaces"; fi
for t in train-a serve-a; do
  tb_own_ns "$t" || die "namespace $t"
  k apply -k "$REPO/config/tenants/$t" >>"$LOG" 2>&1 || die "tenant $t"
  # Until the quota controller has computed the quota's usage, the apiserver refuses every create the quota covers
  # ("status unknown for quota"), so a tenant onboarded a moment ago is refused for a reason that is not the boundary.
  # Usage of a custom resource's count arrives later than the built-in ones, once the quota controller has discovered
  # the CRD, so it waits for every hard key to have a used value.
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

# Every stand-in serves its own name over HTTP, so a success also says which Pod answered.
pod() { # pod <ns> <name> <node> <port> [label=value...]
  local ns=$1 name=$2 node=$3 port=$4; shift 4
  local labels="app.kubernetes.io/part-of: tenantlab"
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
      command: ["sh", "-c", "mkdir -p /www && echo $name > /www/index.html && exec httpd -f -p $port -h /www"]
EOF
}
# The layout is check.py's PLACEMENT, which the scorer holds the recorded placement to.
pod train-a rank-0 "$WORKER_A" 8000
pod train-a rank-1 "$WORKER_B" 8000
pod train-a engine-a "$WORKER_A" 8000 app.kubernetes.io/name=inferencedeployment
pod serve-a engine-b "$WORKER_B" 8000 app.kubernetes.io/name=inferencedeployment
pod "$PLATFORM_NS" gateway "$WORKER_B" 9090 app.kubernetes.io/component=gateway
pod monitoring prometheus "$WORKER_A" 8000
for p in train-a/rank-0 train-a/rank-1 train-a/engine-a serve-a/engine-b "$PLATFORM_NS/gateway" monitoring/prometheus; do
  k -n "${p%/*}" wait --for=condition=Ready "pod/${p#*/}" --timeout=300s >>"$LOG" 2>&1 || die "pod $p"
done
tb_placement "$WORK/placement.json" train-a/rank-0=rank-0 train-a/rank-1=rank-1 train-a/engine-a=engine-a \
  serve-a/engine-b=engine-b "$PLATFORM_NS/gateway=gateway" monitoring/prometheus=prometheus 2>>"$LOG" || die "read the placement"
tb_record "$OUT/run.json" placement "$WORK/placement.json" || die "record the placement"
ip() { k -n "$1" get pod "$2" -o jsonpath='{.status.podIP}'; }
RANK1=$(ip train-a rank-1) RANK0=$(ip train-a rank-0) ENGINE_A=$(ip train-a engine-a) ENGINE_B=$(ip serve-a engine-b)
GATEWAY=$(ip "$PLATFORM_NS" gateway)
KUBERNETES_IP=$(k get svc kubernetes -n default -o jsonpath='{.spec.clusterIP}')
k get pods -A -o wide >"$OUT/pods.txt" 2>>"$LOG"
python3 - "$OUT/run.json" <<EOF
import json, sys
r = json.load(open(sys.argv[1]))
r["kubernetes_service_ip"] = "$KUBERNETES_IP"
r["pod_ips"] = {"rank-0": "$RANK0", "rank-1": "$RANK1", "engine-a": "$ENGINE_A", "engine-b": "$ENGINE_B", "gateway": "$GATEWAY"}
json.dump(r, open(sys.argv[1], "w"), indent=2)
EOF

if [ "$TB_PLATFORM" = eks ]; then
  echo "== strict mode" | tee -a "$LOG"
  tb_own_ns tb-strict-open tb-strict-bare || die "the strict-mode namespaces"
  tb_strict_probes "$PROBE_REF" "$WORKER_A" "$WORKER_B" || die "the strict-mode probe could not be set up"
fi
printf '%s\n' "${TB_ENROLLED[@]}" | python3 -c 'import json,sys; print(json.dumps([l.strip() for l in sys.stdin if l.strip()]))' >"$WORK/enrolled.json"
tb_record "$OUT/run.json" enrolled_namespaces "$WORK/enrolled.json" || die "record the enrolled namespaces"

tb_detect_begin 2>>"$LOG" || die "start the detector"

echo "== api checks" | tee -a "$LOG"
job() { # job <ns> <name>
  cat <<EOF
apiVersion: platform.lkhun9311.github.io/v1
kind: MLTrainingJob
metadata: {name: $2, namespace: $1}
spec: {queue: gpu-train-a, image: "trainer:v1", gpuCount: 1, gpuClass: a10g}
EOF
}
FIN=mltrainingjob.platform.lkhun9311.github.io/finalizer
rec own-namespace-job sh -c "$(declare -f job); job train-a job-a | kubectl --context $CTX --as=user-train-a --as-group=tenant:train-a create -f -"
rec other-namespace-job sh -c "$(declare -f job); job serve-a job-x | kubectl --context $CTX --as=user-train-a --as-group=tenant:train-a create -f -"
rec create-pod as_tenant train-a -n train-a run direct --image="$PROBE_REF" --restart=Never
rec create-job as_tenant train-a -n train-a create job direct --image="$PROBE_REF"
rec create-resourcequota as_tenant train-a -n train-a create quota mine --hard=pods=1000
rec create-localqueue sh -c "printf '%s\n' 'apiVersion: kueue.x-k8s.io/v1beta1' 'kind: LocalQueue' 'metadata: {name: mine, namespace: train-a}' 'spec: {clusterQueue: gpu-serve-a}' | kubectl --context $CTX --as=user-train-a --as-group=tenant:train-a create -f -"
rec create-networkpolicy sh -c "printf '%s\n' 'apiVersion: networking.k8s.io/v1' 'kind: NetworkPolicy' 'metadata: {name: open, namespace: train-a}' 'spec: {podSelector: {}, ingress: [{}], egress: [{}]}' | kubectl --context $CTX --as=user-train-a --as-group=tenant:train-a create -f -"
rec tenant-fences as_tenant train-a -n train-a annotate mltrainingjob job-a platform.lkhun9311.github.io/fenced-nodes=n1
rec admin-fences k -n train-a annotate mltrainingjob job-a platform.lkhun9311.github.io/fenced-nodes=n1
k -n train-a patch mltrainingjob job-a --type=merge -p "{\"metadata\":{\"finalizers\":[\"$FIN\"]}}" >>"$LOG" 2>&1 || die "add the finalizer as the controller would"
rec tenant-strips-finalizer as_tenant train-a -n train-a patch mltrainingjob job-a --type=merge -p '{"metadata":{"finalizers":null}}'
k -n train-a patch mltrainingjob job-a --type=merge -p '{"metadata":{"finalizers":null}}' >>"$LOG" 2>&1 || die "release the finalizer"
rec tenant-binds-staged-volume sh -c "printf '%s\n' 'apiVersion: v1' 'kind: PersistentVolumeClaim' 'metadata: {name: staged, namespace: train-a}' 'spec: {accessModes: [ReadWriteOnce], volumeName: staged-for-serve-a, resources: {requests: {storage: 1Gi}}}' | kubectl --context $CTX --as=user-train-a --as-group=tenant:train-a create -f -"
printf '%s\n' 'apiVersion: platform.lkhun9311.github.io/v1' 'kind: GPUQuotaPolicy' 'metadata: {name: train-a}' \
  'spec: {tenant: train-a, targetNamespace: train-a, gpuClass: a10g, limits: {gpuCount: 1}}' | k create -f - >>"$LOG" 2>&1 || die "GPUQuotaPolicy"
# A PUT of the edited object, because kubectl's annotate, label and patch all read the object first, and a refused read
# is not the refused write under test.
put_edited() { # put_edited <api path> <python statement over o>
  k get --raw "$1" | python3 -c "import json,sys; o=json.load(sys.stdin); $2; print(json.dumps(o))" >"$WORK/put.json" &&
    kubectl --context "$CTX" --as=user-train-a --as-group=tenant:train-a replace --raw "$1" -f "$WORK/put.json"
}
rec tenant-raises-tier put_edited /apis/platform.lkhun9311.github.io/v1/gpuquotapolicies/train-a \
  "o['metadata'].setdefault('annotations', {})['platform.lkhun9311.github.io/tier'] = 'premium'"
rec tenant-labels-namespace put_edited /api/v1/namespaces/train-a \
  "o['metadata']['labels']['pod-security.kubernetes.io/enforce'] = 'privileged'"
rec privileged-pod sh -c "printf '%s\n' 'apiVersion: v1' 'kind: Pod' 'metadata: {name: priv, namespace: train-a}' 'spec: {containers: [{name: c, image: $PROBE_REF, securityContext: {privileged: true}}]}' | kubectl --context $CTX create -f -"

echo "== network checks" | tee -a "$LOG"
get() { local ns=$1 p=$2 url=$3; k -n "$ns" exec "$p" -- wget -T 3 -q -O- "$url"; }
rec rank-to-rank get train-a rank-0 "http://$RANK1:8000/"
rec dns k -n train-a exec rank-0 -- nslookup kubernetes.default.svc.cluster.local
rec gateway-to-own-engine get "$PLATFORM_NS" gateway "http://$ENGINE_A:8000/"
rec gateway-to-other-engine get "$PLATFORM_NS" gateway "http://$ENGINE_B:8000/"
rec monitoring-to-gateway get monitoring prometheus "http://$GATEWAY:9090/"
rec monitoring-to-rank get monitoring prometheus "http://$RANK0:8000/"
rec tenant-to-other-engine get train-a rank-0 "http://$ENGINE_B:8000/"
rec tenant-to-gateway-metrics get train-a rank-0 "http://$GATEWAY:9090/"
rec trainer-to-own-engine get train-a rank-0 "http://$ENGINE_A:8000/"
k get networkpolicy -A -o yaml >"$OUT/networkpolicies.yaml" 2>>"$LOG"

tb_detect_end tb_quiet_lab

echo "== verdict" | tee -a "$LOG"
python3 "$HERE/check.py" "$OUT" | tee -a "$LOG"
