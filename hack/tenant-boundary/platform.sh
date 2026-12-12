# shellcheck shell=bash
# What run.sh and attacks.sh do differently on kind and on EKS, sourced by both.
#
#   TB_PLATFORM=kind (the default): a throwaway kind cluster the script creates, with Calico at a pinned manifest.
#   TB_PLATFORM=eks: an existing cluster made for the run, whose VPC CNI enforces NetworkPolicy in strict mode.
#     TB_CONTEXT and TB_CONFIRM_CONTEXT name its kubectl context, twice, so a typo cannot pick another cluster.
#     TB_ADDON_JSON is `aws eks describe-addon --addon-name vpc-cni` for it, read by the session, which holds the AWS
#     credential; the scripts themselves call no AWS API.
#
# The caller defines k (kubectl on the run's context), rec, die, LOG and WORK before calling anything here.
# Like hack/lib/kind-owned.sh it never calls `set`, never `cd`s and installs no traps.

TB_PLATFORM=${TB_PLATFORM:-kind}
# Strict mode denies every Pod with no policy, CoreDNS included (cni-network-policy-configure.html, step 1).
# Calico on kind leaves a namespace with no policy open, so the EKS run gives exactly the namespaces the kind run leaves
# unpoliced an allow-all policy of this name, and no tenant namespace ever gets one.
TB_ENROL_POLICY=tb-enrol-allow-all
# Every namespace a run creates carries this label with the run's own value, set in the same request that creates it.
# Cleanup, the script's and the session's, deletes by that label only, so a namespace another invocation made under the
# same name is never deleted by this one.
TB_RUN_LABEL=tenant-boundary.lkhun9311.github.io/run
TB_RUN_ID=${TB_RUN_ID:-$(date -u +%Y%m%dT%H%M%SZ)-$$}

# tb_eks_preflight: the EKS run's settings, refused before anything is created.
tb_eks_preflight() {
  [ -n "${TB_CONTEXT:-}" ] || { echo "refuse: TB_PLATFORM=eks needs TB_CONTEXT, the dedicated cluster's kubectl context" >&2; return 2; }
  [ "${TB_CONFIRM_CONTEXT:-}" = "$TB_CONTEXT" ] || { echo "refuse: set TB_CONFIRM_CONTEXT=$TB_CONTEXT to run on that cluster" >&2; return 2; }
  # kind-platform is the shared development cluster, and kind-* is never an EKS cluster.
  case "$TB_CONTEXT" in
    kind-*) echo "refuse: $TB_CONTEXT is a kind context, and TB_PLATFORM=eks runs only on EKS" >&2; return 2 ;;
  esac
  [ -s "${TB_ADDON_JSON:-}" ] || { echo "refuse: TB_PLATFORM=eks needs TB_ADDON_JSON, the vpc-cni add-on as aws eks describe-addon prints it" >&2; return 2; }
  python3 -c 'import json,sys; a=json.load(open(sys.argv[1]))["addon"]; sys.exit(0 if a.get("addonName") == "vpc-cni" else 1)' "$TB_ADDON_JSON" 2>/dev/null ||
    { echo "refuse: $TB_ADDON_JSON is not a describe-addon answer for vpc-cni" >&2; return 2; }
  # A context name is an alias, so the cluster it addresses is checked against the session's own answer for the cluster.
  # The add-on answer must be for that cluster too, or the run would pair one cluster's DaemonSet with another's add-on.
  [ -s "${TB_CLUSTER_JSON:-}" ] || { echo "refuse: TB_PLATFORM=eks needs TB_CLUSTER_JSON, the cluster as aws eks describe-cluster prints it" >&2; return 2; }
  local server
  server=$(kubectl config view --minify --context "$TB_CONTEXT" -o jsonpath='{.clusters[0].cluster.server}' 2>&1) ||
    { echo "refuse: could not read the server of context $TB_CONTEXT: $server" >&2; return 2; }
  python3 - "$TB_CLUSTER_JSON" "$TB_ADDON_JSON" "$server" <<'EOF' || return 2
import json, sys
c = json.load(open(sys.argv[1]))["cluster"]
a = json.load(open(sys.argv[2]))["addon"]
if not c.get("endpoint") or c["endpoint"] != sys.argv[3]:
    sys.exit(f"refuse: the context addresses {sys.argv[3]!r}, not cluster {c.get('name')!r} at {c.get('endpoint')!r}")
if a.get("clusterName") != c.get("name"):
    sys.exit(f"refuse: the add-on answer is for cluster {a.get('clusterName')!r}, not {c.get('name')!r}")
EOF
}

# tb_own_ns <ns>...: creates each namespace with `kubectl create`, which fails on AlreadyExists, labelled with this run.
# Only a namespace this request created is recorded, in CREATED_NS and in $OUT/created-namespaces.txt as
# "<ns> <label>=<run>", whose selector the session deletes by if the script was cut short before its own cleanup.
tb_own_ns() {
  local ns
  for ns in "$@"; do
    k create -f - >>"$LOG" 2>&1 <<EOF || { echo "could not create namespace $ns as this run's own" >&2; return 1; }
apiVersion: v1
kind: Namespace
metadata: {name: $ns, labels: {$TB_RUN_LABEL: "$TB_RUN_ID"}}
EOF
    CREATED_NS+=("$ns")
    printf '%s %s=%s\n' "$ns" "$TB_RUN_LABEL" "$TB_RUN_ID" >>"$OUT/created-namespaces.txt"
  done
}

# tb_delete_own <ns>...: deletes those of the namespaces that carry this run's label, and leaves any other alone.
tb_delete_own() {
  local ns run
  for ns in "$@"; do
    run=$(k get namespace "$ns" --ignore-not-found -o "jsonpath={.metadata.labels.${TB_RUN_LABEL//./\\.}}" 2>>"$LOG") || continue
    [ "$run" = "$TB_RUN_ID" ] || continue
    k delete namespace "$ns" --ignore-not-found --wait=false >>"$LOG" 2>&1 || true
  done
}

# tb_absent <kubectl get arguments...>: succeeds when the object is absent, fails when it exists, and fails loudly when
# it cannot be read, so a failed read never passes for an absent object.
tb_absent() {
  local out
  out=$(k get "$@" --ignore-not-found -o name 2>&1) || { echo "refuse: could not read $*: $out" >&2; return 2; }
  [ -z "$out" ] || { echo "refuse: $out already exists on $CTX" >&2; return 1; }
}

# tb_workers: the two Ready, schedulable nodes that are not control planes, sorted, one per line.
# Exactly two, because the layout pins each Pod to worker A or B, and a third would leave the scheduler a choice.
# A GPU node, tainted nvidia.com/gpu as every GPU group of the cluster is, is not a worker: only the contract's real
# engine runs there, placed by its own toleration, and no stand-in is ever pinned to it.
tb_workers() {
  k get nodes -l '!node-role.kubernetes.io/control-plane' -o json | python3 -c '
import json, sys
items = json.load(sys.stdin)["items"]
gpu = lambda n: any(t.get("key") == "nvidia.com/gpu" for t in n["spec"].get("taints") or [])
ready = sorted(n["metadata"]["name"] for n in items if not n["spec"].get("unschedulable") and not gpu(n)
               and any(c["type"] == "Ready" and c["status"] == "True" for c in n["status"].get("conditions", [])))
if len(ready) != 2:
    sys.exit(f"expected two Ready, schedulable workers, found {len(ready)}: {ready}")
print("\n".join(ready))'
}

# tb_record <run.json> <key> <json file>: sets run.json's <key> to the JSON the file holds.
tb_record() {
  python3 - "$1" "$2" "$3" <<'EOF'
import json, sys
path, key, src = sys.argv[1:]
r = json.load(open(path))
r[key] = json.load(open(src))
json.dump(r, open(path, "w"), indent=2)
EOF
}

# tb_node_facts <out> <node...>: each node's zone, instance type, kubelet and node group, as the API reports them.
tb_node_facts() {
  local out=$1; shift
  k get nodes "$@" -o json | python3 -c '
import json, sys
facts = {}
for n in json.load(sys.stdin)["items"]:
    l = n["metadata"].get("labels", {})
    facts[n["metadata"]["name"]] = {
        "zone": l.get("topology.kubernetes.io/zone"),
        "instance_type": l.get("node.kubernetes.io/instance-type"),
        "nodegroup": l.get("eks.amazonaws.com/nodegroup"),
        "kubelet": n["status"]["nodeInfo"]["kubeletVersion"],
        "os_image": n["status"]["nodeInfo"]["osImage"],
    }
print(json.dumps(facts))' >"$out"
}

# tb_placement <out> <ns/pod=name...>: the node each named Pod actually runs on, keyed by its short name.
tb_placement() {
  local out=$1 spec ns pod name node
  shift
  printf '{' >"$out"
  local sep=""
  for spec in "$@"; do
    name=${spec#*=}; ns=${spec%%/*}; pod=${spec%=*}; pod=${pod#*/}
    node=$(k -n "$ns" get pod "$pod" -o jsonpath='{.spec.nodeName}') || return 1
    [ -n "$node" ] || { echo "$ns/$pod has no node" >&2; return 1; }
    printf '%s"%s": "%s"' "$sep" "$name" "$node" >>"$out"
    sep=", "
  done
  printf '}\n' >>"$out"
}

# tb_eks_cni_facts <out> <dir>: the VPC CNI as the add-on API reports it and as the aws-node DaemonSet runs it.
# The raw answers are kept in <dir> beside the facts, so the facts can be derived again from what the cluster said.
tb_eks_cni_facts() {
  local out=$1 dir=$2 server
  k -n kube-system get daemonset aws-node -o json >"$dir/aws-node.json" || return 1
  cp "$TB_ADDON_JSON" "$dir/vpc-cni-addon.json" && cp "$TB_CLUSTER_JSON" "$dir/eks-cluster.json" || return 1
  server=$(k config view --minify -o jsonpath='{.clusters[0].cluster.server}') || return 1
  python3 "$(dirname "${BASH_SOURCE[0]}")/cni_facts.py" "$dir/aws-node.json" "$dir/vpc-cni-addon.json" "$dir/eks-cluster.json" \
    "$server" >"$out"
}

# tb_enrol_yaml <ns>: the allow-all policy strict mode needs in a namespace the kind run leaves without policies.
tb_enrol_yaml() {
  cat <<EOF
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata: {name: $TB_ENROL_POLICY, namespace: $1, labels: {app.kubernetes.io/part-of: tenant-boundary}}
spec:
  podSelector: {}
  policyTypes: [Ingress, Egress]
  ingress: [{}]
  egress: [{}]
EOF
}

# tb_enrol <ns...>: applies the allow-all policy in each namespace and appends it to TB_ENROLLED.
# A tenant namespace is refused here as well as by the scorer, so the run stops before it voids its own checks.
TB_ENROLLED=()
tb_enrol() {
  local ns
  for ns in "$@"; do
    case "$ns" in train-a | serve-a) echo "refuse: $ns is a tenant namespace under test" >&2; return 1 ;; esac
    tb_enrol_yaml "$ns" | k apply -f - >>"$LOG" 2>&1 || return 1
    TB_ENROLLED+=("$ns")
  done
}

# tb_strict_probes: shows strict mode at work, as four records the scorer reads (provenance.STRICT_PROBES).
# opena and openb sit in an enrolled namespace on the two workers, and bare in a namespace with no policy at all.
# Under standard mode or Calico, opena reaches bare; under strict mode bare is cut off both ways while opena still
# reaches openb and bare still answers itself, so a probe that never started cannot pass for an isolated one.
# The VPC CNI applies policies to Pods created directly too, but keys a Pod by the part of its name before the last
# hyphen, so these names have none and no probe shares its key with another Pod (cni-network-policy.html,
# Considerations).
tb_strict_probes() { # tb_strict_probes <image> <worker A> <worker B>
  local img=$1 a=$2 b=$3 p
  # The caller made both namespaces with tb_own_ns.
  tb_enrol tb-strict-open || return 1
  for p in "tb-strict-open opena $a" "tb-strict-open openb $b" "tb-strict-bare bare $b"; do
    # shellcheck disable=SC2086 # three words, split on purpose
    set -- $p
    k apply -f - >>"$LOG" 2>&1 <<EOF || return 1
apiVersion: v1
kind: Pod
metadata: {name: $2, namespace: $1, labels: {app.kubernetes.io/part-of: tenant-boundary}}
spec:
  nodeName: $3
  automountServiceAccountToken: false
  containers:
    - name: c
      image: $img
      command: ["sh", "-c", "mkdir -p /www && echo $2 > /www/index.html && exec httpd -f -p 8000 -h /www"]
EOF
  done
  for p in tb-strict-open/opena tb-strict-open/openb tb-strict-bare/bare; do
    k -n "${p%/*}" wait --for=condition=Ready "pod/${p#*/}" --timeout=300s >>"$LOG" 2>&1 || return 1
  done
  local ob bare
  ob=$(k -n tb-strict-open get pod openb -o jsonpath='{.status.podIP}')
  bare=$(k -n tb-strict-bare get pod bare -o jsonpath='{.status.podIP}')
  rec eks-strict-control k -n tb-strict-open exec opena -- wget -T 3 -q -O- "http://$ob:8000/"
  rec eks-strict-bare-local k -n tb-strict-bare exec bare -- wget -T 3 -q -O- "http://127.0.0.1:8000/"
  rec eks-strict-bare-ingress k -n tb-strict-open exec opena -- wget -T 3 -q -O- "http://$bare:8000/"
  rec eks-strict-bare-egress k -n tb-strict-bare exec bare -- wget -T 3 -q -O- "http://$ob:8000/"
  tb_delete_own tb-strict-open tb-strict-bare
}
