#!/usr/bin/env bash
# shellcheck disable=SC2016 # the stub bodies are written literally; they expand when the stubs run
# Runs every hack/ script that creates a kind cluster against stubs in which its cluster name is already taken by
# someone else, and checks that none of them deletes it (issue #702) or writes to it.
# Each script stops as a setup failure, at its own refusal or at a stubbed step, and its cleanup then runs.
# A script that deleted by name, before create or in its cleanup, makes a kind delete or docker rm call here.
# A script that took the cluster over makes a kind load call or a kubectl call that changes something.
#
# The scripts run in a committed copy of the tree, with kind, docker, kubectl, make, go, kustomize, helm and curl
# stubbed, so no cluster, image or network is touched.
set -euo pipefail
REPO=$(cd "$(dirname "$0")/../.." && pwd)
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
fail=0
ok() { echo "ok: $*"; }
bad() { echo "FAIL: $*"; fail=1; }

# Each script, then any argument it needs to reach its cluster step; OUTDIR becomes a fresh directory per script.
SCRIPTS=(
  hack/a10g-gateway-kind.sh hack/checkpoint-resume.sh hack/control-api-kind.sh hack/distributed-partial-placement.sh
  hack/distributed-restart-kind.sh hack/eks-serve/gpu-case/rehearse-owui-kind.sh
  hack/eks-serve/holdcap-study/rehearse-kind.sh hack/eks-serve/prefix-route-study/rehearse-kind.sh
  "hack/fragmentation-cluster.sh up" hack/gateway-replica-limit.sh "hack/gateway-shared-ratelimit/run.sh OUTDIR"
  hack/gie-epp/rehearse-kind.sh hack/gpu-fault-reaction.sh hack/linux-diag/run.sh hack/m5b-gateway-path.sh
  hack/m7-evidence-trail.sh hack/mlops-lineage.sh hack/multi-pod-ddp.sh hack/net-diag/run.sh
  hack/restart-lifecycle-kind.sh hack/simulator-kubelet-restart.sh hack/stranded-campaign-v2.sh
  hack/takeover-drill/drill.sh "hack/tenant-boundary/attacks.sh OUTDIR" "hack/tenant-boundary/run.sh OUTDIR"
  hack/test/rehearse-kueue-gitops.sh hack/test/rehearse-m5b-arms.sh hack/test/rehearse-m5c-deploy.sh
  hack/test/rehearse-m5c-failures.sh hack/test/rehearse-m5c-matrix.sh hack/test/rehearse-prospective-admission.sh
  hack/test/rehearse-train-session.sh hack/usage-ledger-kind.sh hack/gateway-alert-delivery.sh hack/gpu-alert-delivery.sh
  hack/tracing-kind.sh hack/kserve-backend-kind.sh hack/test/rehearse-four-gpu.sh hack/eks-serve/gpu-case/rehearse-triton-kind.sh
  hack/e2e-kind/run.sh hack/control-api-tracing-kind.sh hack/engine-weight-cache-kind.sh hack/argo-revert-drill.sh
  hack/billing-e2e-kind.sh hack/serving-failover/rehearse-kind.sh hack/model-release/grpc-rehearse-kind.sh hack/m1-m4-kind-e2e.sh hack/m6-kind-e2e.sh "hack/slo-autoscaling.sh up"
  hack/tenant-artifact-kind.sh hack/engine-mtls-kind.sh hack/billing-e2e-kind/rehearse-eks-path.sh
  "hack/ray-elastic/run.sh OUTDIR" hack/triton-rollout-kind.sh hack/autoscale-late/rehearse-kind.sh hack/wrong-answers/rehearse-kind.sh
  hack/weighted-release/rehearse-kind.sh
  hack/platform-metered-kind.sh
  hack/gpu-class-kind.sh
  hack/meter-replicas/rehearse-eks-path.sh
)
# A script whose default name is new per run is given a fixed one, so it too finds its name taken.
# The alert scripts read a chart they never get to install here, so an empty file stands in for it.
# e2e-kind also gates on free memory and free host ports, which the stubbed kind never uses, so both gates are off;
# its target and work directory are pinned so a caller's E2E_CONTEXT or E2E_WORK cannot take it elsewhere.
declare -A ENVS=([hack/kserve-backend-kind.sh]=CLUSTER=kserve-backend [hack/engine-weight-cache-kind.sh]=CLUSTER=weight-cache
  [hack/gateway-alert-delivery.sh]=CHART=$TMP/chart.tgz
  [hack/billing-e2e-kind.sh]=MIN_AVAIL_GIB=0
  [hack/billing-e2e-kind/rehearse-eks-path.sh]="MIN_AVAIL_GIB=0 ALLOW_OTHER_KIND=1"
  [hack/meter-replicas/rehearse-eks-path.sh]="MIN_AVAIL_GIB=0 ALLOW_OTHER_KIND=1 OUT=studies-rehearsal"
  [hack/gpu-alert-delivery.sh]=CHART=$TMP/chart.tgz [hack/gie-epp/rehearse-kind.sh]=GIE_PINNED=1
  [hack/eks-serve/gpu-case/rehearse-triton-kind.sh]="KIND_CLUSTER=gpucase-triton MIN_AVAIL_GIB=0"
  [hack/e2e-kind/run.sh]="E2E_CLUSTER=e2e-check E2E_MIN_AVAIL_GIB=0 E2E_PORT_CHECK=0 E2E_CONTEXT= E2E_WORK=$TMP/e2e-work"
  [hack/argo-revert-drill.sh]=MIN_AVAIL_GIB=0 [hack/model-release/grpc-rehearse-kind.sh]=MIN_FREE_GIB=0
  [hack/tenant-artifact-kind.sh]="CLUSTER=tenant-artifact MEM_GB=0"
  [hack/engine-mtls-kind.sh]="CLUSTER=engine-mtls MEM_GB=0"
  [hack/triton-rollout-kind.sh]="CLUSTER=triton-rollout MIN_AVAIL_GIB=0"
  [hack/autoscale-late/rehearse-kind.sh]="OUT=late-rehearsal"
  [hack/wrong-answers/rehearse-kind.sh]="OUT=wrong-rehearsal"
  [hack/weighted-release/rehearse-kind.sh]="OUT=weighted-rehearsal CLUSTER=weighted-release"
  [hack/platform-metered-kind.sh]=MIN_AVAIL_GIB=0
  [hack/gpu-class-kind.sh]="MIN_AVAIL_GIB=0 OUT=gpu-class-check")
# gie-epp re-executes itself under taskset on CPUs a CI runner lacks, so it is told it is already pinned.
# The Triton rehearsal names a new cluster per run and gates on free memory, so it gets a fixed name and no gate.
# The GitOps revert drill gates on free memory too, which the stubbed kind never uses.
# The gRPC release rehearsal gates on free memory too.
# The GPU class run gates on free memory too, and its evidence directory is named so no clock is read.
: >"$TMP/chart.tgz"

# Scripts that create or delete a kind cluster and are not run above, each for a stated reason.
# Any other script that does is a new copy of the pattern, and this check fails until it is run above or listed here.
EXEMPT=(
  hack/serving-release.sh                # its own ownership mark, checked by check-serving-release-cluster.sh
  hack/model-release/rehearse-kind.sh    # the same ownership mark, checked by check-model-release-cluster.sh
  hack/aibrix-lane2.sh hack/llmd-kv-lab.sh  # down deletes only a cluster carrying the owner ConfigMap up made
  hack/drill/setup.sh                    # deletes only in a teardown a person runs
  hack/slo-autoscaling.sh                # up is run above; down is a subcommand a person runs
  hack/fragmentation-cluster.sh          # up is run above; down is a subcommand a person runs
  hack/test/rehearse-bringup.sh          # the cluster is made by the span it runs; it deletes through kind-owned
  hack/m5c-gpu-session.sh hack/queuelab-gpu-session.sh  # write user-data for a fresh cloud instance
  hack/lib/kind-owned.sh hack/test/check-kind-owned.sh hack/test/check-serving-release-cluster.sh
  hack/test/check-mps-capability-session.sh
  hack/test/check-eks-rehearsal-node.sh  # reads the create lines of other scripts and runs none
)

R=$TMP/repo
mkdir -p "$R" "$TMP/stubs"
# The working tree's files, so an uncommitted fix is what runs; committed in the copy, so a script that refuses a dirty
# tree reaches its cluster step.
(cd "$REPO" && git ls-files -z --cached --others --exclude-standard | xargs -0 cp --parents -t "$R" 2>/dev/null) || true
(cd "$R" && git init -q && git config gc.auto 0 && git -c user.name=t -c user.email=t@t add -A \
  && git -c user.name=t -c user.email=t@t commit -qm copy)

# Every name any of the scripts would create, so each finds its own name taken.
names() { printf '%s\n' a10g-gw ckpt control-api partial rst rstnfs gpucase hcstudy prefixroute frag gwlimit gwshared \
  gie-epp gpufault platform m7-evidence mlops ddp netdiag rstlife krs stranded takeover-drill tenant-attack tenantlab \
  kueue-gitops m5b-arms-rehearse m5c-rehearse m5c-fail-rehearse m5c-matrix-rehearse prospective-rehearse train-session \
  usage-ledger lddiag-group lddiag-single gwalert mon tracing717 kserve-backend kind-fourgpu gpucase-triton e2e-check weight-cache \
  m1m4 m6-e2e slo-autoscaling argo-revert billing-e2e failover tenant-artifact ray-elastic triton-rollout engine-mtls late-scaling wrong-answers \
  weighted-release platform-metered gpuclass studies-eks; }
# kind lists every name and refuses to create a taken one, as the real kind does.
# With RACE=1 it lists none until the script asks to create, as if another run took the name in between.
printf '%s\n' '#!/usr/bin/env bash' 'echo "kind $*" >>"$CALLS"' \
  'case "$1 $2" in' \
  '  "get clusters") if [ "$RACE" = 1 ] && [ ! -e "$CALLS.raced" ]; then echo "No kind clusters found." >&2; else cat "$NAMES"; fi ;;' \
  '  "get nodes") echo "${4:-x}-control-plane" ;;' \
  '  "create cluster") touch "$CALLS.raced"; echo "node(s) already exist for a cluster with the name" >&2; exit 1 ;;' \
  '  "delete cluster") exit 0 ;;' \
  'esac' 'exit 0' >"$TMP/stubs/kind"
# docker lists a node of someone else's for every taken name, and rm and the rest succeed.
printf '%s\n' '#!/usr/bin/env bash' 'echo "docker $*" >>"$CALLS"' \
  'if [ "$1" = ps ]; then for a in "$@"; do case "$a" in label=io.x-k8s.kind.cluster=*) echo "theirs-${a##*=}" ;; esac; done; fi' \
  'if [ "$1 $2" = "network inspect" ]; then echo "172.18.0.1 "; fi' \
  'exit 0' >"$TMP/stubs/docker"
# The cluster's API and the builds fail, so a script that got past create would stop at its first cluster step.
printf '%s\n' '#!/usr/bin/env bash' 'echo "kubectl $*" >>"$CALLS"' 'exit 1' >"$TMP/stubs/kubectl"
# go build -o leaves a binary that succeeds, so a script that renders its cluster with one reaches its create.
printf '%s\n' '#!/usr/bin/env bash' 'echo "go $*" >>"$CALLS"' \
  'prev=; for a in "$@"; do [ "$prev" = -o ] && cp "$GO_BINARY" "$a"; prev=$a; done' \
  'exit 0' >"$TMP/stubs/go"
# The binary it leaves makes any -dir= directory it is given, as a render step would.
printf '%s\n' '#!/usr/bin/env bash' 'for a in "$@"; do case $a in -dir=*) mkdir -p "${a#-dir=}" ;; esac; done' 'exit 0' >"$TMP/go-binary"
chmod +x "$TMP/go-binary"
for t in make kustomize helm curl; do
  printf '%s\n' '#!/usr/bin/env bash' "echo \"$t \$*\" >>\"\$CALLS\"" 'exit 0' >"$TMP/stubs/$t"
done
chmod +x "$TMP"/stubs/*
names >"$TMP/names"
# control-api-kind.sh and billing-e2e-kind.sh build through ./gradlew, which PATH does not reach, so the copy's
# wrappers are stubs too.
# They are committed in the copy, so the scripts that refuse a dirty tree still see a clean one.
# The gRPC release rehearsal reads its client's java and class path from the wrapper, so for that task it prints both.
printf '%s\n' '#!/usr/bin/env bash' 'echo "gradlew $*" >>"$CALLS"' \
  'case "$*" in *cliCommand*) printf "%s\n" /bin/true stub.jar ;; esac' 'exit 0' >"$R/services/control-api/gradlew"
cp "$R/services/control-api/gradlew" "$R/services/billing/gradlew"
chmod +x "$R/services/control-api/gradlew" "$R/services/billing/gradlew"
git -C "$R" -c user.name=t -c user.email=t@t commit -qam "stub gradlew"
mkdir -p "$R/bin"
cp "$TMP"/stubs/* "$R/bin/"

# These stop before their create when the name looks free, on a pinned digest or a git ref the copy cannot give.
# Only the listed-name case runs for them; check-kind-owned.sh covers the lost race inside ko_create they share.
RACE_SKIP=" hack/gateway-shared-ratelimit/run.sh hack/gie-epp/rehearse-kind.sh hack/simulator-kubelet-restart.sh"
RACE_SKIP+=" hack/test/rehearse-kueue-gitops.sh hack/test/rehearse-train-session.sh hack/meter-replicas/rehearse-eks-path.sh "
# The platform install renders its overlay and holds it to its rules before it builds, and the stubs render nothing.
RACE_SKIP+="hack/platform-metered-kind.sh "
# Every script that runs kind create or kind delete, outside comments and quoted text, is run here or exempt.
# Instance bring-up scripts under dated run directories and golden user-data run on a fresh cloud instance only.
while IFS= read -r f; do
  case " ${SCRIPTS[*]} ${EXEMPT[*]} " in *" $f "*) continue ;; esac
  case $f in hack/*/20[0-9][0-9]-*/*|hack/test/spot-lifecycle/golden/*) continue ;; esac
  # grep reads to the end rather than -q, because -q exits at the first match, sed then dies of SIGPIPE, and under
  # pipefail the pipeline's 141 made every script with an early match look clean (18 of them, e2e-kind among them).
  if sed -e 's/^[[:space:]]*#.*//' -e 's/"[^"]*"//g' -e "s/'[^']*'//g" "$REPO/$f" | grep 'kind \(create\|delete\) cluster' >/dev/null; then
    bad "$f runs kind create or delete but is neither run by this check nor exempt"
  fi
done < <(cd "$REPO" && git ls-files --cached --others --exclude-standard -- 'hack/*.sh')
ok "every script that creates or deletes a kind cluster is run here or exempt"

# What counts as writing to the cluster: loading an image into it, or a kubectl verb that changes an object.
WRITES='^kind load |^kubectl( .*)? (apply|create|patch|delete|replace|set|scale|label|annotate|taint|cordon|drain|edit|expose|run|cp|exec)( |$)'
# The pattern is tried on both shapes of a call, because one that missed the verb right after kubectl passed every script.
for w in "kubectl delete ns demo" "kubectl --context kind-x -n demo apply -f -" "kind load docker-image a --name b"; do
  [[ "$w" =~ $WRITES ]] || bad "the write pattern does not see: $w"
done
for r in "kubectl get pods -n demo" "kubectl --context kind-x version" "kind get clusters"; do
  [[ "$r" =~ $WRITES ]] && bad "the write pattern takes a read for a write: $r"
done
ok "the write pattern sees a verb with and without options before it and passes reads"
# Two cases per script: the name is listed as taken, and the name is taken in a race, after the script's own check.
for race in 0 1; do
  case $race in 0) what="a listed name" reached='^kind get clusters\|^kind create' ;; 1) what="a name lost in a race" reached='^kind create' ;; esac
  for entry in "${SCRIPTS[@]}"; do
    read -r script args <<<"$entry"
    # ONLY names one script to run, for looking at one failure; the full list is what the gate runs.
    if [ -n "${ONLY:-}" ] && [ "$ONLY" != "$script" ]; then continue; fi
    if [ "$race" = 1 ] && [[ $RACE_SKIP == *" $script "* ]]; then echo "not run: $script, $what (see RACE_SKIP)"; continue; fi
    calls=$TMP/calls-$race-${script//\//_}
    : >"$calls"
    args=${args//OUTDIR/$TMP/out-$race-${script//\//_}}
    # Each script starts from the clean copy, because some refuse a tree an earlier script left output in.
    git -C "$R" clean -fdq -e bin/ && git -C "$R" checkout -q .
    rc=0
    # shellcheck disable=SC2086 # args is a word list on purpose
    # shellcheck disable=SC2086 # ENVS holds one assignment or none
    (cd "$R" && env ${ENVS[$script]:-} PATH="$TMP/stubs:$PATH" CALLS="$calls" NAMES="$TMP/names" RACE=$race GO_BINARY="$TMP/go-binary" \
      HOME="$TMP/home" KUBECONFIG="$TMP/kubeconfig" EXDIR="$TMP/ex-$race-${script//\//_}" TMPDIR="$TMP" \
      timeout -k 5 60 bash "$script" $args) >"$calls.out" 2>&1 </dev/null || rc=$?
    removals=$(grep -c '^kind delete\|^docker rm' "$calls" || true)
    # A read is allowed: several scripts look at the cluster they found before they refuse it.
    writes=$(grep -cE "$WRITES" "$calls" || true)
    # A refused run must leave every committed transcript as it was: four scripts emptied theirs as their first act.
    logs=$(git -C "$R" status --porcelain --untracked-files=no -- 'hack/*.log' | tr '\n' ';')
    if [ "$rc" = 124 ] || [ "$rc" = 137 ]; then
      bad "$script, $what: did not stop within 60s: $(tail -3 "$calls.out" | tr '\n' ';')"
    elif [ "$rc" = 0 ]; then
      bad "$script, $what: exited 0 although its cluster name was taken: $(tail -3 "$calls.out" | tr '\n' ';')"
    elif ! grep -q "$reached" "$calls"; then
      # A script that stopped before it reached kind proves nothing about its cluster handling.
      bad "$script, $what: stopped before its cluster step: $(tail -3 "$calls.out" | tr '\n' ';')"
    elif [ "$removals" != 0 ]; then
      bad "$script, $what: deleted a cluster it did not create: $(grep '^kind delete\|^docker rm' "$calls" | tr '\n' ';')"
    elif [ -n "$logs" ]; then
      bad "$script, $what: changed a committed transcript: $logs"
    elif [ "$writes" != 0 ]; then
      bad "$script, $what: wrote to a cluster it did not create: $(grep -E "$WRITES" "$calls" | head -3 | cut -c1-160 | tr '\n' ';')"
    else
      ok "$script, $what: stopped (exit $rc), deleted nothing, wrote nothing and left the committed transcripts alone"
    fi
  done
done

if [ "$fail" != 0 ]; then echo "check-kind-scripts-spare-clusters: FAILED"; exit 1; fi
echo "check-kind-scripts-spare-clusters: all scripts spared the existing clusters"
