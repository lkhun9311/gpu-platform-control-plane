#!/usr/bin/env bash
# SLO autoscaling lab on kind with CPU stub engines (docs/20_SLO_AUTOSCALING.md).
#
#   hack/slo-autoscaling.sh up            cluster, CRDs, RBAC, in-cluster reconciler, load generator
#   hack/slo-autoscaling.sh step          run A: load step up then down, autoscaling on
#   hack/slo-autoscaling.sh outage        run B: metrics turned off on every engine while the load drops
#   hack/slo-autoscaling.sh control       run C: the same step with autoscaling off, one fixed replica
#   hack/slo-autoscaling.sh step-nokeepalive  run A without connection reuse, added after run A (not registered)
#   hack/slo-autoscaling.sh down          delete the cluster
#
# No GPU and no cloud: the engines are hack/slo-autoscaling/engine, which sleeps instead of computing.
# The kubeconfig is a private file under tmp/, so ~/.kube/config is never read or written.
set -euo pipefail

REPO=$(cd "$(dirname "$0")/.." && pwd)
CLUSTER=slo-autoscaling
WORK=$REPO/tmp/slo-autoscaling
KCFG=$WORK/kubeconfig
RUNS=$REPO/hack/slo-autoscaling/runs
NS=slo
KIND_NODE_IMAGE=kindest/node:v1.35.8@sha256:07b2536e30b803ed61d1677a79df6115f798ce64c80f9e22f6ed45afd09323c0
ENGINE_IMAGE=slo-engine:lab
RECONCILER_IMAGE=slo-reconciler:lab
LOADGEN_IMAGE=slo-loadgen:lab
export KUBECONFIG=$KCFG
mkdir -p "$WORK"
# The marker of the cluster up creates is kept beside the kubeconfig, since up and down are two runs.
KO_MARK=$WORK/kind-owned
# shellcheck source=hack/lib/kind-owned.sh
. "$REPO/hack/lib/kind-owned.sh" || exit 2

k() { kubectl --kubeconfig "$KCFG" "$@"; }

build_image() {
	local name=$1 pkg=$2 bin ctx
	ctx=$(mktemp -d "$WORK/build.XXXXXX")
	bin=$(basename "$pkg")
	(cd "$REPO" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$ctx/$bin" "./$pkg")
	# FROM scratch: each binary is static and needs no CA bundle, so there is no base image to pin.
	printf 'FROM scratch\nCOPY %s /%s\nENTRYPOINT ["/%s"]\n' "$bin" "$bin" "$bin" >"$ctx/Dockerfile"
	docker build -q -t "$name" "$ctx" >/dev/null
	rm -rf "$ctx"
}

up() {
	build_image "$ENGINE_IMAGE" hack/slo-autoscaling/engine
	build_image "$RECONCILER_IMAGE" hack/slo-autoscaling/reconciler
	build_image "$LOADGEN_IMAGE" hack/slo-autoscaling/loadgen
	# A cluster of this name that this run did not create is left alone, unless the caller says it is theirs.
	# up used to go on into whatever cluster carried the name and load images and apply manifests there.
	local ko_rc=0
	ko_listed "$CLUSTER" || ko_rc=$?
	case $ko_rc in
	0) # An earlier up of this checkout left its marker, and a cluster whose nodes are still those is this lab's own.
	if [ "${REUSE_CLUSTER:-}" != 1 ] && ! { [ -f "$KO_MARK" ] && [ "$(sed -n 's/^node=//p' "$KO_MARK" | sort)" = "$(ko_nodes "$CLUSTER")" ]; }; then
		echo "a kind cluster named $CLUSTER already exists and no up of this checkout created it; set REUSE_CLUSTER=1 to install into that one" >&2
		exit 1
	fi
	# A cluster made from another checkout left no kubeconfig here, and every call below reads this one.
	kind export kubeconfig --name "$CLUSTER" --kubeconfig "$KCFG" >/dev/null ;;
	1) ko_create "$CLUSTER" "$KO_MARK" --image "$KIND_NODE_IMAGE" --kubeconfig "$KCFG" --wait 120s ;;
	*) echo "could not list the kind clusters, so $CLUSTER cannot be shown to be free" >&2; exit 1 ;;
	esac
	for img in "$ENGINE_IMAGE" "$RECONCILER_IMAGE" "$LOADGEN_IMAGE"; do
		kind load docker-image --name "$CLUSTER" "$img" >/dev/null
	done
	# The reconciler watches GPUQuotaPolicy as well, so every CRD is installed, not only InferenceDeployment.
	k apply --server-side -f "$REPO/config/crd/bases" >/dev/null
	# The generated ClusterRole is what the manager runs with, so the lab proves it grants the autoscaler's reads.
	k apply -f "$REPO/config/rbac/role.yaml" >/dev/null
	k apply -f - >/dev/null <<EOF
apiVersion: v1
kind: Namespace
metadata: {name: $NS}
---
apiVersion: v1
kind: ServiceAccount
metadata: {name: reconciler, namespace: $NS}
---
apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRoleBinding
metadata: {name: slo-reconciler}
roleRef: {apiGroup: rbac.authorization.k8s.io, kind: ClusterRole, name: manager-role}
subjects: [{kind: ServiceAccount, name: reconciler, namespace: $NS}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: reconciler, namespace: $NS}
spec:
  replicas: 1
  selector: {matchLabels: {app: reconciler}}
  template:
    metadata: {labels: {app: reconciler}}
    spec:
      serviceAccountName: reconciler
      containers:
      - {name: reconciler, image: $RECONCILER_IMAGE, imagePullPolicy: Never, args: [--zap-time-encoding=rfc3339nano]}
---
apiVersion: v1
kind: Pod
metadata: {name: loadgen, namespace: $NS}
spec:
  containers:
  - {name: loadgen, image: $LOADGEN_IMAGE, imagePullPolicy: Never, args: [idle]}
EOF
	k -n "$NS" rollout status deploy/reconciler --timeout=120s
	k -n "$NS" wait --for=condition=Ready pod/loadgen --timeout=120s
}

# workload applies the InferenceDeployment under test; $1 is "on" or "off" for autoscaling.
workload() {
	local scaling=""
	if [[ $1 == on ]]; then
		scaling="  autoscaling: {minReplicas: 1, maxReplicas: 4, targetWaitingPerReplica: 2, targetKVCacheUsagePercent: 80, scaleUpCooldown: 15s, scaleDownCooldown: 60s, drainSeconds: 10}"
	fi
	k -n "$NS" delete inferencedeployment chat --ignore-not-found --wait=true >/dev/null
	k -n "$NS" wait --for=delete pod -l app.kubernetes.io/instance=chat --timeout=120s >/dev/null 2>&1 || true
	k apply -f - >/dev/null <<EOF
apiVersion: platform.lkhun9311.github.io/v1
kind: InferenceDeployment
metadata: {name: chat, namespace: $NS}
spec:
  model: {name: stub, storageUri: "s3://stub/none"}
  image: $ENGINE_IMAGE
  gpuCount: 0
  replicas: 1
  port: 8080
$scaling
EOF
	for _ in $(seq 60); do
		[[ $(k -n "$NS" get deploy chat -o jsonpath='{.status.readyReplicas}' 2>/dev/null) == 1 ]] && return 0
		sleep 2
	done
	echo "the workload never became ready" >&2
	return 1
}

# timeline samples the Deployment and the ScalingActive condition once a second until killed.
timeline() {
	local out=$1
	printf 'unix\tspec_replicas\tready_replicas\tpods_total\tpods_terminating\tscaling_active\n' >"$out"
	while true; do
		local now dep pods
		now=$(date +%s.%N)
		dep=$(k -n "$NS" get deploy chat -o jsonpath='{.spec.replicas}{"\t"}{.status.readyReplicas}' 2>/dev/null || true)
		pods=$(k -n "$NS" get pods -l app.kubernetes.io/instance=chat -o jsonpath='{range .items[*]}{.metadata.deletionTimestamp}{"|"}{end}' 2>/dev/null || true)
		local total terminating
		total=$(tr -cd '|' <<<"$pods" | wc -c)
		terminating=$(tr '|' '\n' <<<"$pods" | grep -c . || true)
		printf '%s\t%s\t%s\t%s\t%s\n' "$now" "$dep" "$total" "$terminating" \
			"$(k -n "$NS" get inferencedeployment chat -o jsonpath='{.status.conditions[?(@.type=="ScalingActive")].reason}' 2>/dev/null || true)" >>"$out"
		sleep 1
	done
}

engine_ips() {
	k -n "$NS" get pods -l app.kubernetes.io/instance=chat -o jsonpath='{range .items[?(@.status.podIP)]}{.status.podIP}{","}{end}' | sed 's/,$//'
}

# measure runs one load profile against the workload and keeps every raw record.
measure() {
	local name=$1 scaling=$2 phases=$3 dir
	dir=$RUNS/$(date -u +%Y%m%dT%H%M%SZ)-$name
	mkdir -p "$dir"
	workload "$scaling"
	{
		echo "commit $(git -C "$REPO" rev-parse HEAD)"
		echo "dirty $(git -C "$REPO" status --porcelain -- api internal hack/slo-autoscaling | wc -l)"
		echo "kind_node $KIND_NODE_IMAGE"
		for img in "$ENGINE_IMAGE" "$RECONCILER_IMAGE" "$LOADGEN_IMAGE"; do echo "image $img $(docker image inspect -f '{{.Id}}' "$img")"; done
		echo "phases $phases"
		echo "autoscaling $scaling"
		k -n "$NS" get inferencedeployment chat -o jsonpath='{.spec}'
		echo
	} >"$dir/pins.txt"
	timeline "$dir/timeline.tsv" &
	local tl=$!
	local reconciler_since
	reconciler_since=$(date -u +%Y-%m-%dT%H:%M:%SZ)
	local keepalive=true
	[[ $name == *nokeepalive ]] && keepalive=false
	echo "keepalive $keepalive" >>"$dir/pins.txt"
	k -n "$NS" exec loadgen -- /loadgen run --url "http://chat.$NS.svc:8080/v1/completions" --phases "$phases" --keepalive="$keepalive" >"$dir/requests.jsonl" &
	local lg=$!
	if [[ $name == outage ]]; then
		# The load runs 90s at the step rate, then drops; the metrics go off at the drop and come back 150s later.
		sleep 90
		local ips
		ips=$(engine_ips)
		date +%s.%N >"$dir/metrics_down_at"
		k -n "$NS" exec loadgen -- /loadgen admin --ips "$ips" --metrics down >"$dir/admin.log"
		sleep 150
		date +%s.%N >"$dir/metrics_up_at"
		k -n "$NS" exec loadgen -- /loadgen admin --ips "$(engine_ips)" --metrics up >>"$dir/admin.log"
	fi
	wait "$lg"
	sleep 5
	kill "$tl"
	k -n "$NS" logs deploy/reconciler --since-time="$reconciler_since" >"$dir/reconciler.log"
	k -n "$NS" get inferencedeployment chat -o yaml >"$dir/inferencedeployment.yaml"
	python3 "$REPO/hack/slo-autoscaling/analyze.py" "$dir" | tee "$dir/summary.txt"
}

case ${1:-} in
up) up ;;
step) measure step on "60s:1,120s:6,150s:0.5" ;;
# Added after run A, not registered: the same step with one connection per request, to test whether keep-alive pinning explains A's step violations.
step-nokeepalive) measure step-nokeepalive on "60s:1,120s:6,150s:0.5" ;;
outage) measure outage on "90s:6,240s:0.5" ;;
control) measure control off "60s:1,120s:6" ;;
down) kind delete cluster --name "$CLUSTER" ;;
*)
	sed -n '2,10p' "$0"
	exit 2
	;;
esac
