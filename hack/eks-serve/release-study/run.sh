#!/usr/bin/env bash
# Runs the release gate against a controller-rendered vLLM engine: v1, then three candidates, each restored to the
# saved spec, with a prober sending traffic through the gateway the whole time.
#
# The registration is hack/eks-serve/release-study/README.md, and check_release.py scores what this writes.
# hack/eks-gitops-session.sh calls it with STUDY=release; rehearse-kind.sh calls it on kind against a stand-in engine.
#
#   run.sh prepare   before any card is bought: pin the files the run reads, remove the GitOps engine, make the client
#                    Pod and the tenant key
#   run.sh run       on the card, from the copy prepare pinned: v1, the candidates and their restores, the prober, the
#                    score
#
# prepare copies the runner, its library, the scorer, the prober, the prompt, the releases and the smoke into
# $EXDIR/release-study/tooling, from the commit it records, and run refuses to be any other copy.
# The card is held for hours after prepare, so what is applied and what scores must not depend on the checkout then.
#
# Environment:
#   CONTEXT           kube context (required; never guessed)
#   EXDIR             the session's evidence directory (required); the run writes under $EXDIR/release-study
#   STUDY_DEADLINE    epoch seconds by which the session must begin its teardown (required for run)
#   TEARDOWN_RESERVE  seconds kept free before STUDY_DEADLINE (default 600)
#   REHEARSAL         1 only from rehearse-kind.sh: scores as a rehearsal, and allows WAIT_S and CORRUPT_LKG
#   WAIT_S            rehearsal only: replaces the registered RELEASE_WAIT_S
#   CORRUPT_LKG       rehearsal only: rewrites the saved spec to the 7B weights, so every restore must fail on TTFT
#   RELEASE_CARDS     1 (default): releases/, rendered Recreate on one card
#                     2: releases-surge/, rendered Surge across two cards, with serve-a's GPU quota raised to 2
#   RELEASE_CAPACITY  SPOT (default) or ON_DEMAND, how the session bought the cards; recorded in the summary and scored
#
# Exit 0 is a passing score, 1 a stop or a failing score, 2 incomplete evidence.
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../../.." && pwd)"
# shellcheck source=hack/eks-serve/release-study/lib.sh
. "$HERE/lib.sh"
SUB="${1:-}"
: "${CONTEXT:?CONTEXT must name the cluster}" "${EXDIR:?EXDIR must be set}"
REHEARSAL="${REHEARSAL:-0}"
RELEASE_CARDS="${RELEASE_CARDS:-1}"
case "$RELEASE_CARDS" in
  1) RELEASES_DIR=releases ;;
  2) RELEASES_DIR=releases-surge ;;
  *)
    echo "RELEASE_CARDS must be 1 or 2, not '$RELEASE_CARDS'" >&2
    exit 1
    ;;
esac
RELEASES="$HERE/$RELEASES_DIR"
# How the session bought the cards; the score holds every EKS card to it, so it is recorded and never guessed.
RELEASE_CAPACITY="${RELEASE_CAPACITY:-SPOT}"
case "$RELEASE_CAPACITY" in
  SPOT | ON_DEMAND) ;;
  *)
    echo "RELEASE_CAPACITY must be SPOT or ON_DEMAND, not '$RELEASE_CAPACITY'" >&2
    exit 1
    ;;
esac
TEARDOWN_RESERVE="${TEARDOWN_RESERVE:-600}"
SERVE_NS=serve-a
TENANT=serve-a
NAME=release
# The engine config/serving deploys holds the namespace's one GPU, so it is removed before the gate's first release.
GITOPS_INFD=qwen25-3b-holdcap
GW_NS=gpu-platform-control-plane-system
CLIENT_NS=release-client
CLIENT_IMAGE=python:3.12-slim@sha256:5b5fe805d367f8f5a359ded6ab2652b7f9a206453ee6ee789c0045ba6ec15016
OUT="$EXDIR/release-study"
KEYFILE="$EXDIR/release-key.txt"
mkdir -p "$OUT"
# Absolute, because pin_tooling copies into it from inside the repository, where a relative path names another place.
OUT="$(cd "$OUT" && pwd)" || exit 1
# Every file the run reads, from the repository root; prepare pins exactly these.
TOOLING=(hack/eks-serve/release-study/run.sh hack/eks-serve/release-study/lib.sh hack/eks-serve/release-study/check_release.py
  hack/eks-serve/release-study/probe.py hack/eks-serve/release-study/prompt-40000.txt hack/eks-serve/release-study/SHA256SUMS
  hack/eks-serve/release-study/releases hack/eks-serve/release-study/releases-surge hack/serving-release/smoke.py)
# What a paid prepare requires to be unchanged from the recorded commit: the tooling, and the registration it runs under,
# which nothing reads at run time but which says what the commit's run claims.
CLEAN=("${TOOLING[@]}" hack/eks-serve/release-study/README.md)
PIN="$OUT/tooling"

k() { kubectl --context "$CONTEXT" --request-timeout=30s "$@"; }
log() { printf '%s  %s\n' "$(date -u +%Y-%m-%dT%H:%M:%S.%3NZ)" "$*" | tee -a "$OUT/run.log"; }
# A stop ends the run; what is written is kept, and the scorer reads what is missing as incomplete.
stop() {
  log "STOP: $*"
  printf '%s\n' "$*" >"$OUT/STOPPED"
  exit 1
}

# The registered values are the paid run's; only a rehearsal may shorten the wait or corrupt the saved spec.
if [[ "$REHEARSAL" == 1 ]]; then
  RELEASE_WAIT_S="${WAIT_S:-$RELEASE_WAIT_S}"
  # lib.sh's release_rehearsal_runs says why a corrupted saved spec is defined for one card only.
  [[ "${CORRUPT_LKG:-}" != 1 || "$RELEASE_CARDS" == 1 ]] || stop "CORRUPT_LKG is defined for one card only, not RELEASE_CARDS=$RELEASE_CARDS"
else
  [[ -z "${WAIT_S:-}" ]] || stop "WAIT_S is registered at $RELEASE_WAIT_S s; only a rehearsal may change it"
  [[ -z "${CORRUPT_LKG:-}" ]] || stop "CORRUPT_LKG corrupts the saved spec; only a rehearsal may set it"
fi
[[ "$RELEASE_WAIT_S" =~ ^[1-9][0-9]*$ ]] || stop "WAIT_S must be a positive whole number, got '$RELEASE_WAIT_S'"

in_client() { k -n "$CLIENT_NS" exec client -- "$@"; }
spec_json() { k create --dry-run=client -o json -f "$1"; }

# spec_doc reduces an InferenceDeployment to its identity and spec, so replacing with it is exactly "serve this spec".
spec_doc() {
  jq '{apiVersion, kind,
       metadata: {name: .metadata.name, namespace: .metadata.namespace, labels: (.metadata.labels // {}),
                  annotations: ((.metadata.annotations // {}) | del(."kubectl.kubernetes.io/last-applied-configuration"))},
       spec}'
}

# pin_tooling copies the files the run reads into $PIN, from the recorded commit's own objects when the tree matches it.
# Read from the commit, a file git status cannot see as changed still pins as committed.
# Only a rehearsal of uncommitted changes copies the working files instead, and its log says how many there were.
pin_tooling() {
  local head=$1 dirty=$2
  mkdir -p "$PIN" || stop "make $PIN"
  if [[ -z "$dirty" ]]; then
    git -C "$REPO" archive "$head" -- "${TOOLING[@]}" | tar -x -C "$PIN" || stop "pin the tooling of $head"
  else
    (cd "$REPO" && cp -r --parents "${TOOLING[@]}" "$PIN") || stop "copy the working tooling"
  fi
}

prepare() {
  [[ -z "$(find "$OUT" -mindepth 1 -maxdepth 1 ! -name run.log -print -quit)" ]] || stop "$OUT already holds an earlier attempt's files"
  # A failed read is fatal in a rehearsal too, or a tree with no repository would prepare under no recorded commit.
  local head dirty
  head="$(git -C "$REPO" rev-parse HEAD 2>&1)" || stop "git rev-parse HEAD: $head"
  dirty="$(git -C "$REPO" status --porcelain -- "${CLEAN[@]}" 2>&1)" || stop "git status: $dirty"
  log "prepare on $CONTEXT; tooling at $head, $(grep -c . <<<"$dirty") of its files modified"
  printf '%s\n' "$head" >"$OUT/tooling-commit.txt"
  # The commit recorded is what runs, under the registration it carries, only when neither differs from it.
  # Only a rehearsal may differ.
  [[ -z "$dirty" || "$REHEARSAL" == 1 ]] ||
    stop "the study's files differ from $head, so that commit is not what would run: $(tr '\n' ' ' <<<"$dirty")"
  pin_tooling "$head" "$dirty"
  # From here prepare reads the pinned copy too, so the client is given the same scripts the run will score with.
  REPO="$PIN"
  HERE="$PIN/hack/eks-serve/release-study"
  RELEASES="$HERE/$RELEASES_DIR"
  printf '%s\n' "$RELEASE_CARDS" >"$OUT/cards.txt"
  printf '%s\n' "$RELEASE_CAPACITY" >"$OUT/capacity.txt"
  (cd "$HERE" && sha256sum -c --quiet SHA256SUMS) >>"$OUT/run.log" 2>&1 || stop "the releases or the prompt do not match SHA256SUMS"
  local f
  for f in "$RELEASES"/*.yaml; do
    [[ "$(spec_json "$f" | jq -r '.kind + "/" + .metadata.namespace + "/" + .metadata.name')" == "InferenceDeployment/$SERVE_NS/$NAME" ]] ||
      stop "$(basename "$f") is not InferenceDeployment $SERVE_NS/$NAME"
  done
  # A read that failed is not an absent object, so each read's own status is checked before its answer is used.
  local found
  found="$(k -n "$SERVE_NS" get inferencedeployment "$NAME" --ignore-not-found -o name 2>>"$OUT/run.log")" ||
    stop "could not read InferenceDeployment $SERVE_NS/$NAME, so whether one exists is unknown"
  [[ -z "$found" ]] || stop "InferenceDeployment $SERVE_NS/$NAME already exists; this run starts from none"

  # The serving Application syncs only by hand, so nothing puts the GitOps engine back while the gate runs.
  found="$(k -n "$SERVE_NS" get inferencedeployment "$GITOPS_INFD" --ignore-not-found -o name 2>>"$OUT/run.log")" ||
    stop "could not read InferenceDeployment $SERVE_NS/$GITOPS_INFD, so whether it holds the GPU is unknown"
  if [[ -n "$found" ]]; then
    log "removing the GitOps engine $GITOPS_INFD, which holds $SERVE_NS's one GPU"
    k -n "$SERVE_NS" delete inferencedeployment "$GITOPS_INFD" --wait=true --timeout=300s >>"$OUT/run.log" 2>&1 || stop "delete $GITOPS_INFD"
  fi
  local i n
  for i in $(seq 1 60); do
    n="$(k -n "$SERVE_NS" get pod -l "app.kubernetes.io/instance=$GITOPS_INFD" -o name 2>>"$OUT/run.log" | wc -l)" || n=x
    [[ "$n" == 0 ]] && break
    sleep 5
  done
  [[ "$n" == 0 ]] || stop "the GitOps engine's Pods did not go within 300 s ($n left)"

  # A surge runs the old and the new engine at once, so the namespace's quota must admit two; the session destroys the
  # cluster afterwards, so the raised quota is not put back.
  if [[ "$RELEASE_CARDS" == 2 ]]; then
    log "raising $SERVE_NS's GPU quota to 2 for the surge"
    k patch gpuquotapolicy serve-a-quota --type merge -p '{"spec":{"limits":{"gpuCount":2}}}' >>"$OUT/run.log" 2>&1 ||
      stop "raise serve-a-quota to 2 GPUs"
    local hard=""
    for i in $(seq 1 60); do
      hard="$(k -n "$SERVE_NS" get resourcequota -o json 2>>"$OUT/run.log" | jq -r '[.items[].spec.hard["requests.nvidia.com/gpu"] // empty] | join(",")')" || hard=
      [[ "$hard" == 2 ]] && break
      sleep 5
    done
    [[ "$hard" == 2 ]] || stop "the ResourceQuota in $SERVE_NS did not reach 2 GPUs within 300 s (read '$hard')"
  fi

  # The cluster's API server, not the client, must accept every release before a card is bought.
  # On 2026-12-09 the two-card run's v1 was refused for spec.engine.rollout only after both cards were billing, because
  # EKS serves the CRD from main while the kind rehearsal had installed this branch's.
  # A server-side dry run is strict about unknown fields and passes the admission webhooks, which have no side effects.
  for f in "$RELEASES"/*.yaml; do
    spec_json "$f" | spec_doc | k create --dry-run=server -o name -f - >>"$OUT/run.log" 2>&1 ||
      stop "the cluster's API server refuses $(basename "$f") (see run.log), so its CRD or webhooks are not the ones this study needs"
  done

  # The tenant's key is added to the Secret, never replacing it, and kept outside the evidence directory.
  if [[ ! -s "$KEYFILE" ]]; then
    local key
    key="release-$(head -c 12 /dev/urandom | od -An -tx1 | tr -d ' \n')"
    k -n "$GW_NS" patch secret gateway-api-keys --type merge -p "{\"stringData\":{\"$key\":\"$TENANT\"}}" >>"$OUT/run.log" 2>&1 ||
      stop "add a $TENANT key to gateway-api-keys"
    printf '%s\n' "$key" >"$KEYFILE" || stop "record the key"
  fi

  log "client Pod"
  k create namespace "$CLIENT_NS" --dry-run=client -o yaml | k apply -f - >>"$OUT/run.log" 2>&1 || stop "client namespace"
  k -n "$CLIENT_NS" create configmap release-client --from-file=smoke.py="$REPO/hack/serving-release/smoke.py" \
    --from-file=probe.py="$HERE/probe.py" --from-file=prompt.txt="$HERE/prompt-40000.txt" --dry-run=client -o yaml |
    k apply -f - >>"$OUT/run.log" 2>&1 || stop "client ConfigMap"
  cat <<EOF | k apply -f - >>"$OUT/run.log" 2>&1 || stop "client Pod"
apiVersion: v1
kind: Pod
metadata:
  name: client
  namespace: $CLIENT_NS
spec:
  restartPolicy: Never
  terminationGracePeriodSeconds: 1
  containers:
    - name: client
      image: $CLIENT_IMAGE
      command: ["sleep", "86400"]
      resources:
        requests: {cpu: 100m, memory: 128Mi}
        limits: {cpu: "1", memory: 512Mi}
      volumeMounts:
        - {name: scripts, mountPath: /scripts}
        - {name: work, mountPath: /work}
  volumes:
    - {name: scripts, configMap: {name: release-client}}
    - {name: work, emptyDir: {}}
EOF
  if ! k -n "$CLIENT_NS" wait --for=condition=Ready pod/client --timeout=300s >>"$OUT/run.log" 2>&1; then
    k -n "$CLIENT_NS" describe pod client >"$OUT/client-describe.txt" 2>&1 || true
    k get events -A --sort-by=.lastTimestamp >"$OUT/events.txt" 2>&1 || true
    stop "client Pod not Ready (client-describe.txt, events.txt)"
  fi
  # The scripts the client runs are the committed ones, checked inside the Pod.
  for f in smoke.py:"$REPO/hack/serving-release/smoke.py" probe.py:"$HERE/probe.py" prompt.txt:"$HERE/prompt-40000.txt"; do
    [[ "$(in_client sha256sum "/scripts/${f%%:*}" 2>>"$OUT/run.log" | cut -d' ' -f1)" == "$(sha256sum "${f#*:}" | cut -d' ' -f1)" ]] ||
      stop "/scripts/${f%%:*} in the client is not the committed file"
  done
  local svc
  svc="$(k -n "$GW_NS" get svc -l app.kubernetes.io/component=gateway -o jsonpath='{.items[0].metadata.name}' 2>>"$OUT/run.log")"
  [[ -n "$svc" ]] || stop "no gateway Service in $GW_NS"
  printf 'http://%s.%s.svc:8080/v1/chat/completions\n' "$svc" "$GW_NS" >"$OUT/gateway-url.txt"
  touch "$OUT/prepared"
  log "prepared: gateway $(cat "$OUT/gateway-url.txt"), client Ready"
}

# release_apply replaces the whole object with a spec file and prints the generation the replace produced.
# A refused replace is retried, because a transient API error is not a verdict on the spec; every message goes to the
# log, since the caller reads stdout as the generation.
release_apply() {
  local file=$1 i gen
  for i in 1 2 3; do
    if gen=$(spec_json "$file" 2>>"$OUT/run.log" | spec_doc | k replace -o jsonpath='{.metadata.generation}' -f - 2>>"$OUT/run.log") &&
      [[ $gen =~ ^[0-9]+$ ]]; then
      echo "$gen"
      return 0
    fi
    echo "replace with $file refused (attempt $i)" >>"$OUT/run.log"
    sleep 5
  done
  return 1
}

# await_release waits until the controller observed this generation, rendered this spec's engine and every replica
# of it is Ready, and records the facts of the last poll in wait.json for the scorer.
# A never-Ready engine must have started a Pod of this rendering that ran without becoming Ready, and its restarts are
# counted, because vLLM exiting on a revision it cannot fetch restarts the container, where a slow load does not.
# Whether any Pod of this rendering was ever Ready, and the nodes they ran on, are remembered across polls, because a
# candidate that served briefly and then crashed must not pass as one that never served, and a card replaced mid-run
# must not pass as the card the run started on.
await_release() {
  local gen=$1 file=$2 out=$3 spec deadline infd dep facts pods seen=false restarts=0 ever_ready=false nodes="[]"
  spec="$(spec_json "$file")"
  deadline=$(($(date +%s) + RELEASE_WAIT_S))
  while :; do
    infd=$(k -n "$SERVE_NS" get inferencedeployment "$NAME" -o json 2>>"$OUT/run.log") || infd=
    dep=$(k -n "$SERVE_NS" get deploy "$NAME" -o json 2>>"$OUT/run.log") || dep=
    facts=$(jq -cn --argjson i "${infd:-null}" --argjson d "${dep:-null}" --argjson gen "$gen" --argjson s "$spec" '
      ($s.spec.model.name) as $m | ($s.spec.model.storageUri | ltrimstr("hf://")) as $repo
      | ($s.spec.engine.vllm.modelRevision) as $rev | ($d.spec.template.spec.containers[0]) as $c
      | {wantGeneration: $gen,
         readError: ($i == null or $d == null),
         observedGeneration: ($i.status.observedGeneration // 0),
         phase: $i.status.phase,
         renderedArgs: $c.args, renderedImage: $c.image, renderedStrategy: $d.spec.strategy,
         renderedNew: ($c != null and ($c.args // [])[0] == $repo and $c.image == $s.spec.image
                       and (($c.args // []) | index("--served-model-name=" + $m)) != null
                       and (($c.args // []) | index("--revision=" + $rev)) != null),
         replicasConverged: ($d != null
           and ($d.status.observedGeneration // 0) == $d.metadata.generation
           and ($d.spec.replicas // 0) > 0
           and ($d.status.replicas // 0) == $d.spec.replicas
           and ($d.status.updatedReplicas // 0) == $d.spec.replicas
           and ($d.status.readyReplicas // 0) == $d.spec.replicas
           and ($d.status.terminatingReplicas // 0) == 0),
         infdStatus: $i.status, deploymentStatus: $d.status}
      | .ready = ((.readError | not) and .observedGeneration >= $gen and .phase == "Ready"
                  and (($i.status.readyReplicas // 0) > 0) and .renderedNew and .replicasConverged)' 2>>"$OUT/run.log") ||
      facts='{"readError": true, "ready": false}'
    if [[ -n "$dep" ]]; then
      pods=$(k -n "$SERVE_NS" get pods -o json \
        -l "$(jq -r '.spec.selector.matchLabels // {} | to_entries | map("\(.key)=\(.value)") | join(",")' <<<"$dep" 2>>"$OUT/run.log")" \
        2>>"$OUT/run.log") || pods=
      # Remembered across polls, because the probes restart the container and one sample can miss it running.
      local now_seen now_restarts now_ready now_nodes
      read -r now_seen now_restarts now_ready now_nodes < <(jq -r --argjson p "${pods:-null}" --argjson s "$spec" -n '
        ($s.spec.model.name) as $m | ($s.spec.engine.vllm.modelRevision) as $rev
        | [$p.items[]? | select((.spec.containers[0].args // []) | (index("--served-model-name=" + $m) != null and index("--revision=" + $rev) != null))]
        | ([.[] | .spec.nodeName // empty] | unique | tojson) as $n
        | [.[] | (.status.containerStatuses[0] // {})]
        | "\(any(.[]; .ready == false and (.state.running != null or (.restartCount // 0) > 0))) \([.[].restartCount // 0] | max // 0) \(any(.[]; .ready == true)) \($n)"' 2>>"$OUT/run.log") ||
        now_seen=false
      [[ "$now_seen" == true ]] && seen=true
      [[ "$now_ready" == true ]] && ever_ready=true
      [[ "${now_restarts:-0}" =~ ^[0-9]+$ ]] && ((now_restarts > restarts)) && restarts=$now_restarts
      nodes="$(jq -cn --argjson a "$nodes" --argjson b "${now_nodes:-[]}" '$a + $b | unique' 2>>"$OUT/run.log")" || nodes="[]"
    fi
    if [[ "$(jq -r .ready <<<"$facts")" == true ]]; then
      jq --argjson r "$restarts" --argjson n "$nodes" '. + {result: "ready", newPodRestarts: $r, newPodReadySeen: true, engineNodes: $n}' \
        <<<"$facts" >"$out"
      return 0
    fi
    if (($(date +%s) >= deadline)); then
      jq -c '[.items[]? | {name: .metadata.name, served: (.spec.containers[0].args // [] | map(select(startswith("--served-model-name"))) | first),
        state: (.status.containerStatuses[0].state // {} | keys), restarts: .status.containerStatuses[0].restartCount,
        ready: .status.containerStatuses[0].ready}]' <<<"${pods:-null}" >>"$OUT/run.log" 2>&1
      jq --argjson waited "$RELEASE_WAIT_S" --argjson seen "$seen" --argjson r "$restarts" --argjson ready "$ever_ready" --argjson n "$nodes" \
        '. + {newPodStartedUnready: $seen, newPodRestarts: $r, newPodReadySeen: $ready, engineNodes: $n,
              result: (if .readError then "read-error" else "timeout" end), waitedSeconds: $waited}' \
        <<<"$facts" >"$out"
      return 1
    fi
    sleep 5
  done
}

json_array_or_null() {
  local v
  v=$(jq -cs 'if length == 1 and (.[0] | type) == "array" then .[0] else null end' "$1" 2>/dev/null)
  echo "${v:-null}"
}

json_or_null() {
  local v
  v=$(jq -cs 'if length == 1 and (.[0] | type) == "object" then .[0] else null end' "$1" 2>/dev/null)
  echo "${v:-null}"
}

# set_target tells the prober which phase it is in and which model to ask for; it is written before each apply, so a
# probe sent after the apply is never credited to the release before it.
set_target() {
  # shellcheck disable=SC2016 # the positional parameters are the remote shell's, so they must not expand here.
  in_client sh -c 'printf "%s %s\n" "$1" "$2" >/work/target.tmp && mv /work/target.tmp /work/target' _ "$1" "$2" >>"$OUT/run.log" 2>&1 ||
    stop "could not tell the prober the phase $1"
}

# verify is the one check every release gets: Ready at its own generation, then the smoke from the client Pod.
# The smoke runs after a failed wait too, because what the gateway answered is the evidence of why it failed.
verify() {
  local gen=$1 file=$2 dir=$3 bound=$4 model id smoke_exit ready=pass
  model="$(spec_json "$file" | jq -r .spec.model.name)"
  await_release "$gen" "$file" "$dir/wait.json" || ready=fail
  id="$(basename "$(dirname "$dir")")-$(basename "$dir")-$(date +%s%N)"
  timeout --kill-after=5 $((RELEASE_SMOKE_BUDGET_S + 60)) kubectl --context "$CONTEXT" -n "$CLIENT_NS" exec client -- \
    python3 -I /scripts/smoke.py --url "$(cat "$OUT/gateway-url.txt")" --key "$(cat "$KEYFILE")" --model "$model" \
    --ttft-bound-ms "$bound" --requests 3 --warmup 1 --max-tokens 16 --prompt-file /scripts/prompt.txt \
    --budget-s "$RELEASE_SMOKE_BUDGET_S" --raw "/work/$id.raw" >"$dir/smoke.json" 2>>"$OUT/run.log"
  smoke_exit=$?
  in_client cat "/work/$id.raw" >"$dir/smoke-raw.txt" 2>>"$OUT/run.log" || echo "no raw smoke output for $id" >>"$OUT/run.log"
  jq -n --argjson gen "$gen" --arg model "$model" --argjson exit "$smoke_exit" \
    --argjson wait "$(json_or_null "$dir/wait.json")" --argjson smoke "$(json_or_null "$dir/smoke.json")" \
    '{applied: true, generation: $gen, model: $model, wait: $wait, smoke: $smoke, smokeExit: $exit}' >"$dir/evidence.json"
  log "  ready $ready, smoke exit $smoke_exit: $(jq -c '[.requests[]? | {status, ttft_ms, causes}]' "$dir/smoke.json" 2>/dev/null)"
}

# await_served waits, at most RELEASE_SERVED_DWELL_S, until the prober's last three records are of this phase and
# served, so the phase that follows starts from a release that answers.
# It decides nothing: check_release.py reads the same records, and a phase that never got there fails there.
await_served() {
  local phase=$1 deadline=$(($(date +%s) + RELEASE_SERVED_DWELL_S)) tail3
  while (($(date +%s) < deadline)); do
    tail3="$(in_client tail -n 3 /work/probe.jsonl 2>>"$OUT/run.log")" || tail3=
    if [[ "$(jq -s --arg p "$phase" 'length == 3 and all(.[]; .phase == $p and .ok == true)' <<<"$tail3" 2>/dev/null)" == true ]]; then
      log "  $phase served three probes in a row"
      return 0
    fi
    sleep 2
  done
  log "  $phase did not serve three probes in a row within ${RELEASE_SERVED_DWELL_S} s"
  return 1
}

snapshot() { k -n "$SERVE_NS" get inferencedeployment "$NAME" -o yaml >"$1" 2>>"$OUT/run.log"; }

gpu_nodes() {
  k get nodes -l platform.lkhun9311.github.io/gpu=true -o json 2>>"$OUT/run.log" | jq '[.items[] | {name: .metadata.name,
    providerID: .spec.providerID, instanceType: .metadata.labels["node.kubernetes.io/instance-type"],
    nodegroup: .metadata.labels["eks.amazonaws.com/nodegroup"],
    capacityType: .metadata.labels["eks.amazonaws.com/capacityType"]}] | sort_by(.name)' >"$1" 2>>"$OUT/run.log" || echo null >"$1"
}

# release runs one phase: target, apply, verify; an apply the API never accepted is recorded as such, never as a fail.
release() {
  local phase=$1 file=$2 dir=$3 bound=$4 gen
  mkdir -p "$dir"
  set_target "$phase" "$(spec_json "$file" | jq -r .spec.model.name)"
  if gen=$(release_apply "$file"); then
    verify "$gen" "$file" "$dir" "$bound"
  else
    log "  $phase did not apply"
    echo '{"applied": false}' >"$dir/evidence.json"
  fi
}

# stop_probe waits for the prober's end record rather than for its process: the prober is an orphan of the exec's
# shell, nothing in the Pod reaps it, and a zombie answers kill -0 as if it were running.
# A copy that failed, or a prober that never wrote its end, leaves a file the scorer reads as incomplete.
stop_probe() {
  # shellcheck disable=SC2016 # the command substitution runs in the client Pod's shell.
  in_client sh -c 'touch /work/stop; for i in $(seq 1 30); do tail -n 1 /work/probe.jsonl | grep -q "\"end\": true" && exit 0; sleep 1; done; exit 1' \
    >>"$OUT/run.log" 2>&1 || log "the prober wrote no end record within 30 s"
  in_client cat /work/probe.jsonl >"$OUT/probe.jsonl" 2>>"$OUT/run.log" || log "could not copy the prober's records"
  in_client cat /work/probe.err >"$OUT/probe-stderr.txt" 2>>"$OUT/run.log" || true
}

run() {
  [[ -f "$OUT/prepared" && ! -e "$OUT/v1" ]] || stop "run needs a prepared $OUT with no earlier run in it"
  : "${STUDY_DEADLINE:?STUDY_DEADLINE must be set}"
  local budget ceiling bound lkg_model c
  # Only the pinned copy may run, because the library, the releases and the scorer are read beside the runner itself.
  [[ "$HERE" == "$(cd "$PIN/hack/eks-serve/release-study" 2>/dev/null && pwd)" ]] ||
    stop "run executes only the runner prepare pinned, $PIN/hack/eks-serve/release-study/run.sh, not $HERE/run.sh; nothing was released"
  budget="$(release_budget)"
  (($(date +%s) + budget + TEARDOWN_RESERVE <= STUDY_DEADLINE)) ||
    stop "the run's ${budget} s and the ${TEARDOWN_RESERVE} s reserve do not fit before the deadline $(date -u -d "@$STUDY_DEADLINE" +%H:%M:%SZ)"
  ceiling="$(python3 -I -c 'import sys; sys.path.insert(0, sys.argv[1]); import check_release; print(check_release.V1_CEILING_MS)' "$HERE")" ||
    stop "could not read the v1 ceiling from check_release.py"
  log "run: wait ${RELEASE_WAIT_S} s, smoke ${RELEASE_SMOKE_BUDGET_S} s, v1 ceiling ${ceiling} ms, rehearsal ${REHEARSAL}, corrupt_lkg ${CORRUPT_LKG:-0}"

  in_client sh -c 'rm -f /work/stop /work/target; printf "v1 none\n" >/work/target' >>"$OUT/run.log" 2>&1 || stop "prober target"
  # shellcheck disable=SC2016 # the positional parameters are the remote shell's, so they must not expand here.
  in_client sh -c 'nohup python3 -I /scripts/probe.py --url "$1" --key "$2" --target-file /work/target --stop-file /work/stop \
    --interval-s "$3" --timeout-s "$4" >/work/probe.jsonl 2>/work/probe.err & echo $! >/work/probe.pid' _ \
    "$(cat "$OUT/gateway-url.txt")" "$(cat "$KEYFILE")" "$RELEASE_PROBE_INTERVAL_S" "$RELEASE_PROBE_TIMEOUT_S" \
    >>"$OUT/run.log" 2>&1 || stop "start the prober"

  # The GPU nodes at the start and the end: a card replaced in between is a different experiment, not a slow release.
  gpu_nodes "$OUT/nodes-start.json"
  log "== v1"
  mkdir -p "$OUT/v1"
  set_target v1 "$(spec_json "$RELEASES/v1.yaml" | jq -r .spec.model.name)"
  spec_json "$RELEASES/v1.yaml" | spec_doc | k create -f - >>"$OUT/run.log" 2>&1 || stop "create v1"
  verify "$(k -n "$SERVE_NS" get inferencedeployment "$NAME" -o jsonpath='{.metadata.generation}')" "$RELEASES/v1.yaml" "$OUT/v1" "$ceiling"
  # The node is read from v1's engine, so the score can tell an EKS card from a kind node.
  local pod node
  pod="$(k -n "$SERVE_NS" get pod -l "app.kubernetes.io/instance=$NAME" -o jsonpath='{.items[0].metadata.name}' 2>>"$OUT/run.log")"
  node="$(k -n "$SERVE_NS" get pod "$pod" -o jsonpath='{.spec.nodeName}' 2>>"$OUT/run.log")"
  k get node "$node" -o json 2>>"$OUT/run.log" | jq '{name: .metadata.name, providerID: .spec.providerID,
    instanceType: .metadata.labels["node.kubernetes.io/instance-type"], nodegroup: .metadata.labels["eks.amazonaws.com/nodegroup"]}' \
    >"$OUT/node.json" || echo null >"$OUT/node.json"
  # A running v1 is not by that fact a good one, so it is saved, and the bound set, only once it passed its ceiling.
  bound="$(python3 -I "$HERE/check_release.py" --cards "$RELEASE_CARDS" --derive-bound "$OUT/v1/evidence.json" 2>>"$OUT/run.log")" || {
    stop_probe
    stop "v1 did not pass its own smoke under ${ceiling} ms, so there is no last known good spec and no bound"
  }
  log "v1 passed; every later release is held to ${bound} ms"
  await_served v1 || true
  LKG="$OUT/last-known-good.json"
  k -n "$SERVE_NS" get inferencedeployment "$NAME" -o json | spec_doc >"$LKG" || stop "save last known good"
  if [[ "${CORRUPT_LKG:-0}" == 1 ]]; then
    { jq '.spec.model.storageUri = "hf://Qwen/Qwen2.5-7B-Instruct" | .spec.engine.vllm.modelRevision = "a09a35458c702b33eeacc393d103063234e8bc28"' \
      "$LKG" >"$LKG.tmp" && mv "$LKG.tmp" "$LKG"; } || stop "corrupt the saved spec"
    log "CORRUPT_LKG=1: the saved spec now renders the 7B weights; every restore must fail on TTFT"
  fi
  lkg_model="$(jq -r .spec.model.name "$LKG")"

  for c in "${RELEASE_CANDIDATES[@]}"; do
    (($(date +%s) + 2 * $(release_verify_s) + 300 + TEARDOWN_RESERVE <= STUDY_DEADLINE)) || {
      stop_probe
      stop "no time left for candidate $c and its restore before the deadline"
    }
    log "== candidate $c"
    mkdir -p "$OUT/$c"
    snapshot "$OUT/$c/before.yaml"
    release "$c/candidate" "$RELEASES/$c.yaml" "$OUT/$c/candidate" "$bound"
    snapshot "$OUT/$c/candidate-cr.yaml"
    log "  restoring last known good ($lkg_model)"
    release "$c/restore" "$LKG" "$OUT/$c/restore" "$bound"
    await_served "$c/restore" || true
    snapshot "$OUT/$c/after.yaml"
  done
  stop_probe
  gpu_nodes "$OUT/nodes-end.json"

  local rows=()
  for c in "${RELEASE_CANDIDATES[@]}"; do
    rows+=("$(jq -n --arg n "$c" --argjson run "$(json_or_null "$OUT/$c/candidate/evidence.json")" \
      --argjson rest "$(json_or_null "$OUT/$c/restore/evidence.json")" '{candidate: $n, run: $run, restore: $rest}')")
  done
  printf '%s\n' "${rows[@]}" | jq -s --argjson v1 "$(json_or_null "$OUT/v1/evidence.json")" --argjson bound "$bound" \
    --argjson node "$(json_or_null "$OUT/node.json")" --argjson corrupt "$([[ "${CORRUPT_LKG:-0}" == 1 ]] && echo true || echo false)" \
    --argjson cards "$RELEASE_CARDS" --arg capacity "$RELEASE_CAPACITY" --argjson ns "$(json_array_or_null "$OUT/nodes-start.json")" --argjson ne "$(json_array_or_null "$OUT/nodes-end.json")" \
    --arg probe "$(sha256sum "$OUT/probe.jsonl" 2>/dev/null | cut -d' ' -f1)" \
    '{v1: $v1, ttftBoundMs: $bound, node: $node, corruptLastKnownGood: $corrupt, cards: $cards, capacity: $capacity, nodesStart: $ns, nodesEnd: $ne,
      probeSha256: $probe, candidates: .}' >"$OUT/evidence-summary.json" ||
    stop "write the summary"
  local expect=gpu judgement status
  [[ "$REHEARSAL" == 1 ]] && expect=rehearsal
  [[ "${CORRUPT_LKG:-0}" == 1 ]] && expect=corrupted-lkg
  judgement="$(python3 -I "$HERE/check_release.py" --expect "$expect" --cards "$RELEASE_CARDS" --probe "$OUT/probe.jsonl" "$OUT/evidence-summary.json" 2>>"$OUT/run.log")"
  status=$?
  jq --argjson j "$(jq -c 'select(type == "object")' <<<"$judgement" 2>/dev/null || echo null)" \
    '. + {verdict: ($j.verdict // "checker-failed"), judgement: $j}' "$OUT/evidence-summary.json" >"$OUT/summary.json" || stop "write summary.json"
  rm -f "$OUT/evidence-summary.json"
  jq -r '"verdict: \(.verdict) (--expect '"$expect"' --cards '"$RELEASE_CARDS"')", (.judgement.rows[]? | "\(.candidate): \(.result), restore \(.restore)"),
    (.judgement.problems[]? | "problem: \(.)"), (.judgement.service // {} | to_entries[] | "service \(.key): \(.value | tojson)")' \
    "$OUT/summary.json" >"$OUT/verdict.txt"
  log "== score"
  tee -a "$OUT/run.log" <"$OUT/verdict.txt"
  case $status in
    0) return 0 ;;
    1) return 1 ;;
    *) return 2 ;;
  esac
}

case "$SUB" in
  prepare) prepare ;;
  run) run ;;
  *) echo "usage: $0 prepare|run" >&2; exit 2 ;;
esac
