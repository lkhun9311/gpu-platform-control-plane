#!/usr/bin/env bash
# Runs the GPU observability timeline and the sustained capacity ladder on one A10G, against a controller-rendered vLLM
# engine, from a client Pod in the cluster.
#
# The registration is hack/eks-serve/observe-study/README.md.
# experiments/gpu-observability-timeline/timeline.py and experiments/gateway-sustained-capacity/ladder.py score what
# this writes; hack/eks-gitops-session.sh calls it with STUDY=observe.
#
#   run.sh prepare   before any card is bought: pin the files the run reads, remove the GitOps engine, create this
#                    study's engine (Pending until the card joins), the GPU exporter, the client Pod and the tenant key
#   run.sh run       on the card, from the copy prepare pinned: the timeline cell, then the ladder until its search
#                    closes or the deadline nears, then the scores
#
# Environment:
#   CONTEXT           kube context (required; never guessed)
#   EXDIR             the session's evidence directory (required); the run writes under $EXDIR/observe-study
#   STUDY_DEADLINE    epoch seconds by which the session must begin its teardown (required for run)
#   TEARDOWN_RESERVE  seconds kept free before STUDY_DEADLINE (default 600)
#   OBSERVE_CONTRACT  registered ladder contract, full by default or the reduced registration
#   REHEARSAL         1 only from rehearse-kind.sh: the stand-in engine, the contract with time scaled by REHEARSAL_SCALE,
#                     and uncommitted files allowed
#   REHEARSAL_SCALE   rehearsal only: the time scale (default 0.1)
#
# Exit 0 when both cells scored (whatever they found), 1 on a stop, 2 when a scorer refused its evidence.
set -uo pipefail

HERE="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
REPO="$(cd "$HERE/../../.." && pwd)"
SUB="${1:-}"
: "${CONTEXT:?CONTEXT must name the cluster}" "${EXDIR:?EXDIR must be set}"
REHEARSAL="${REHEARSAL:-0}"
TEARDOWN_RESERVE="${TEARDOWN_RESERVE:-600}"
OBSERVE_CONTRACT="${OBSERVE_CONTRACT:-experiments/gateway-sustained-capacity/contract.json}"
case "$OBSERVE_CONTRACT" in
  experiments/gateway-sustained-capacity/contract.json | experiments/gateway-sustained-capacity/contract-reduced.json) ;;
  *) echo "OBSERVE_CONTRACT must name a registered full or reduced contract, not '$OBSERVE_CONTRACT'" >&2; exit 1 ;;
esac
SERVE_NS=serve-a
TENANT=serve-a
NAME=observe
# The engine config/serving deploys holds the namespace's one GPU, so it is removed before this study's engine.
GITOPS_INFD=qwen25-3b-holdcap
GW_NS=gpu-platform-control-plane-system
CLIENT_NS=observe-client
CLIENT_IMAGE=python:3.12-slim@sha256:5b5fe805d367f8f5a359ded6ab2652b7f9a206453ee6ee789c0045ba6ec15016
OUT="$EXDIR/observe-study"
KEYFILE="$EXDIR/observe-key.txt"
mkdir -p "$OUT"
OUT="$(cd "$OUT" && pwd)" || exit 1
TOOLING=(hack/eks-serve/observe-study/run.sh hack/eks-serve/observe-study/engine.yaml
  experiments/gateway-sustained-capacity/contract.json experiments/gateway-sustained-capacity/contract-reduced.json
  experiments/gateway-sustained-capacity/ladder.py
  experiments/gpu-observability-timeline/timeline.py experiments/gpu-observability-timeline/sampler.py
  experiments/a10g-capacity/kit/analysis.py config/dcgm-exporter)
CLEAN=("${TOOLING[@]}" hack/eks-serve/observe-study/README.md cmd/capacityrun internal/bench)
PIN="$OUT/tooling"

k() { kubectl --context "$CONTEXT" --request-timeout=30s "$@"; }
log() { printf '%s  %s\n' "$(date -u +%Y-%m-%dT%H:%M:%S.%3NZ)" "$*" | tee -a "$OUT/run.log"; }
stop() {
  log "STOP: $*"
  printf '%s\n' "$*" >"$OUT/STOPPED"
  exit 1
}
in_client() { k -n "$CLIENT_NS" exec client -- "$@"; }
# A long exec, such as a 15 min hold, outlives the 30 s request timeout every other call keeps.
in_client_long() { kubectl --context "$CONTEXT" -n "$CLIENT_NS" exec client -- "$@"; }

[[ "$REHEARSAL" == 1 || -z "${REHEARSAL_SCALE:-}${ENGINE_FILE:-}${ENGINE_WAIT_S:-}" ]] ||
  stop "REHEARSAL_SCALE, ENGINE_FILE and ENGINE_WAIT_S replace the registered values; only a rehearsal may set them"
# A real engine downloads its weights and compiles its graphs; a rehearsal's stand-in that is not up in minutes is broken.
ENGINE_WAIT_S="${ENGINE_WAIT_S:-1800}"

pin_tooling() {
  local head=$1 dirty=$2
  mkdir -p "$PIN" || stop "make $PIN"
  if [[ -z "$dirty" ]]; then
    git -C "$REPO" archive "$head" -- "${TOOLING[@]}" | tar -x -C "$PIN" || stop "pin the tooling of $head"
  else
    (cd "$REPO" && cp -r --parents "${TOOLING[@]}" "$PIN") || stop "copy the working tooling"
  fi
}

# The exporter as config/dcgm-exporter ships it, plus the three fields this cell reads beside utilisation.
# They are added here rather than in the shared list because the queuelab observer reads that list as its whole contract.
dcgm_overlay() {
  python3 -c '
import sys, yaml
docs = [d for d in yaml.safe_load_all(sys.stdin) if d]
n = 0
for d in docs:
    if d["kind"] == "ConfigMap" and d["metadata"]["name"].endswith("dcgm-exporter-metrics"):
        key = "queuelab-metrics.csv"
        d["data"][key] = d["data"][key].rstrip("\n") + "\n" + "\n".join([
            "DCGM_FI_DEV_FB_USED, gauge, Framebuffer memory used (in MiB).",
            "DCGM_FI_DEV_FB_FREE, gauge, Framebuffer memory free (in MiB).",
            "DCGM_FI_DEV_POWER_USAGE, gauge, Power draw (in W)."]) + "\n"
        n += 1
if n != 1:
    sys.exit("config/dcgm-exporter no longer holds one metrics ConfigMap (found %d)" % n)
print(yaml.safe_dump_all(docs))'
}

prepare() {
  [[ -z "$(find "$OUT" -mindepth 1 -maxdepth 1 ! -name run.log -print -quit)" ]] || stop "$OUT already holds an earlier attempt's files"
  local head dirty i sum want
  head="$(git -C "$REPO" rev-parse HEAD 2>&1)" || stop "git rev-parse HEAD: $head"
  dirty="$(git -C "$REPO" status --porcelain -- "${CLEAN[@]}" 2>&1)" || stop "git status: $dirty"
  log "prepare on $CONTEXT; tooling at $head, $(grep -c . <<<"$dirty") of its files modified"
  printf '%s\n' "$head" >"$OUT/tooling-commit.txt"
  [[ -z "$dirty" || "$REHEARSAL" == 1 ]] ||
    stop "the study's files differ from $head, so that commit is not what would run: $(tr '\n' ' ' <<<"$dirty")"
  pin_tooling "$head" "$dirty"
  # The sender is built from the same commit and static, so the client image needs nothing but Python.
  mkdir -p "$PIN/bin"
  (cd "$REPO" && CGO_ENABLED=0 go build -trimpath -o "$PIN/bin/capacityrun" ./cmd/capacityrun) >>"$OUT/run.log" 2>&1 ||
    stop "build capacityrun"
  C="$PIN/$OBSERVE_CONTRACT"
  if [[ "$REHEARSAL" == 1 ]]; then
    python3 -I "$PIN/experiments/gateway-sustained-capacity/ladder.py" scaled "$C" "${REHEARSAL_SCALE:-0.1}" >"$PIN/contract.json" ||
      stop "scale the contract"
  else
    cp "$C" "$PIN/contract.json" || stop "copy the contract"
  fi

  local found
  found="$(k -n "$SERVE_NS" get inferencedeployment "$NAME" --ignore-not-found -o name 2>>"$OUT/run.log")" ||
    stop "could not read InferenceDeployment $SERVE_NS/$NAME"
  [[ -z "$found" ]] || stop "InferenceDeployment $SERVE_NS/$NAME already exists; this run starts from none"
  found="$(k -n "$SERVE_NS" get inferencedeployment "$GITOPS_INFD" --ignore-not-found -o name 2>>"$OUT/run.log")" ||
    stop "could not read InferenceDeployment $SERVE_NS/$GITOPS_INFD, so whether it holds the GPU is unknown"
  if [[ -n "$found" ]]; then
    log "removing the GitOps engine $GITOPS_INFD, which holds $SERVE_NS's one GPU"
    k -n "$SERVE_NS" delete inferencedeployment "$GITOPS_INFD" --wait=true --timeout=300s >>"$OUT/run.log" 2>&1 || stop "delete $GITOPS_INFD"
  fi
  log "this study's engine, Pending until the card joins"
  local engine="$PIN/hack/eks-serve/observe-study/engine.yaml"
  [[ -z "${ENGINE_FILE:-}" ]] || engine="$ENGINE_FILE"
  cp "$engine" "$OUT/engine-applied.yaml" || stop "record the engine"
  k apply -f "$engine" >>"$OUT/run.log" 2>&1 || stop "apply the engine"

  log "the GPU exporter, with power and memory beside utilisation"
  kustomize build "$PIN/config/dcgm-exporter" | dcgm_overlay >"$OUT/dcgm-exporter.yaml" || stop "render the GPU exporter"
  k apply -f "$OUT/dcgm-exporter.yaml" >>"$OUT/run.log" 2>&1 || stop "apply the GPU exporter"

  log "tenant key"
  local key
  key="obs-$(od -An -N12 -tx1 /dev/urandom | tr -d ' \n')" || stop "make a key"
  printf '%s\n' "$key" >"$KEYFILE"
  k -n "$GW_NS" patch secret gateway-api-keys --type merge -p "{\"stringData\":{\"$key\":\"$TENANT\"}}" >>"$OUT/run.log" 2>&1 ||
    stop "add a $TENANT key to gateway-api-keys"

  log "client Pod"
  k create namespace "$CLIENT_NS" --dry-run=client -o yaml | k apply -f - >>"$OUT/run.log" 2>&1 || stop "client namespace"
  # The client is kept off the GPU node, whose CPU the engine's own process needs, by the GPU taint it does not tolerate.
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
      command: ["sleep", "100000"]
      resources:
        # The request is what the CPU node has left beside the GitOps stack; the limit lets the sender burst.
        requests: {cpu: 250m, memory: 256Mi}
        limits: {cpu: "2", memory: 1Gi}
      volumeMounts:
        - {name: work, mountPath: /work}
  volumes:
    - {name: work, emptyDir: {}}
EOF
  k -n "$CLIENT_NS" wait --for=condition=Ready pod/client --timeout=300s >>"$OUT/run.log" 2>&1 || {
    k -n "$CLIENT_NS" describe pod client >"$OUT/client-describe.txt" 2>&1 || true
    stop "client Pod not Ready (client-describe.txt)"
  }
  # kubectl cp rides on the exec stream, which has dropped bytes on EKS before, so every file is checked in the Pod.
  for f in bin/capacityrun contract.json experiments/gateway-sustained-capacity/ladder.py \
    experiments/gpu-observability-timeline/sampler.py; do
    want="$(sha256sum "$PIN/$f" | cut -d' ' -f1)"
    for i in 1 2 3; do
      k cp "$PIN/$f" "$CLIENT_NS/client:/work/$(basename "$f")" >>"$OUT/run.log" 2>&1
      sum="$(in_client sha256sum "/work/$(basename "$f")" 2>>"$OUT/run.log" | cut -d' ' -f1)"
      [[ "$sum" == "$want" ]] && break
      log "the copy of $f did not match (attempt $i)"
    done
    [[ "$sum" == "$want" ]] || stop "could not copy $f into the client intact"
  done
  in_client chmod +x /work/capacityrun >>"$OUT/run.log" 2>&1 || stop "chmod capacityrun"
  local svc
  svc="$(k -n "$GW_NS" get svc -l app.kubernetes.io/component=gateway -o jsonpath='{.items[0].metadata.name}' 2>>"$OUT/run.log")"
  [[ -n "$svc" ]] || stop "no gateway Service in $GW_NS"
  {
    printf 'gateway=http://%s.%s.svc:8080\n' "$svc" "$GW_NS"
    printf 'direct=http://%s.%s.svc:%s\n' "$NAME" "$SERVE_NS" "$(python3 -c 'import sys, yaml; print(yaml.safe_load(open(sys.argv[1]))["spec"]["port"])' "$OUT/engine-applied.yaml")"
    printf 'dcgm=http://dcgm-exporter.%s.svc:9400/metrics\n' "$GW_NS"
  } >"$OUT/targets.txt"
  log "prepared: $(tr '\n' ' ' <"$OUT/targets.txt")"
}

target() { sed -n "s/^$1=//p" "$OUT/targets.txt"; }
left() { echo $((STUDY_DEADLINE - TEARDOWN_RESERVE - $(date +%s))); }
cj() { python3 -c 'import json,sys; c=json.load(open(sys.argv[1])); print(eval(sys.argv[2], {}, {"c": c}))' "$PIN/contract.json" "$1"; }

# stage DIR SEGMENTS SEED TARGET_NAME PREFIX: one capacityrun stage in the client, its directory copied out whole.
# The key goes with both paths; the engine ignores it, so the two paths differ only in the hop.
stage() {
  local dir=$1 segs=$2 seed=$3 tname=$4 prefix=$5 rc=0 remote
  remote="/work/stages/$prefix"
  in_client mkdir -p /work/stages >>"$OUT/run.log" 2>&1
  in_client_long /work/capacityrun stage --contract /work/contract.json --segments "$segs" --seed "$seed" \
    --target "$(target "$tname")" --api-key "$(cat "$KEYFILE")" --out "$remote" --request-id-prefix "$prefix" \
    >>"$OUT/run.log" 2>&1 || rc=$?
  mkdir -p "$dir"
  in_client tar -C "$remote" -cf - . 2>>"$OUT/run.log" | tar -x -C "$dir" || log "could not copy $remote whole"
  printf '%s\n' "$rc" >"$dir/capacityrun-exit.txt"
  return "$rc"
}

sampler_start() { # REMOTE_FILE
  # shellcheck disable=SC2016 # the arguments expand in the client's shell.
  in_client sh -c 'rm -f /work/sampler.stop; nohup python3 -I /work/sampler.py --engine "$1" --dcgm "$2" --out "$3" \
    --stop-file /work/sampler.stop >/work/sampler.err 2>&1 &' _ "$(target direct)/metrics" "$(target dcgm)" "$1" \
    >>"$OUT/run.log" 2>&1 || stop "start the sampler"
}
sampler_stop() { # REMOTE_FILE LOCAL_FILE
  # shellcheck disable=SC2016 # the loop runs in the client's shell.
  in_client sh -c 'touch /work/sampler.stop; for i in $(seq 1 10); do tail -n 1 "$1" | grep -q "\"end\": true" && exit 0; sleep 1; done; exit 1' \
    _ "$1" >>"$OUT/run.log" 2>&1 || log "the sampler did not write its end line"
  in_client cat "$1" >"$2" 2>>"$OUT/run.log" || log "could not copy $1"
}
pod_now() { in_client python3 -c 'import time; print(f"{time.time():.3f}")'; }

# engine_idle waits until the engine holds no request.
# It fails when the engine is still busy at the timeout, because the next stage would then measure the last one's queue.
engine_idle() {
  # Named before the first look, so a timeout that is over by then ends as undrained and not as an unset variable.
  local end=$(($(date +%s) + $(cj 'c["ladder"]["drain_gauge_timeout_s"]'))) busy=unread
  while (($(date +%s) < end)); do
    busy="$(in_client python3 -c '
import re, sys, urllib.request
t = urllib.request.urlopen(sys.argv[1], timeout=5).read().decode()
values = [float(m.group(1)) for m in re.finditer(r"^vllm:num_requests_(?:running|waiting)(?:\{[^}]*\})?\s+(\S+)$", t, re.M)]
print("none" if not values else "idle" if sum(values) == 0 else sum(values))' \
      "$(target direct)/metrics" 2>>"$OUT/run.log")" || busy=x
    [[ "$busy" == idle ]] && break
    sleep 2
  done
  [[ "$busy" == idle ]] || {
    log "the engine still held requests ($busy) after the drain timeout"
    return 1
  }
}

# drain: an idle engine, then the contract's idle, so no stage starts on another's queue.
drain() {
  engine_idle || return 1
  sleep "$(cj 'c["ladder"]["drain_idle_s"]')"
}

engine_ready() {
  local end=$(($(date +%s) + ENGINE_WAIT_S)) pods
  while (($(date +%s) < end)); do
    pods="$(k -n "$SERVE_NS" get pod -l "app.kubernetes.io/instance=$NAME" -o name 2>>"$OUT/run.log" | wc -l)"
    ((pods >= 1)) && break
    sleep 10
  done
  k -n "$SERVE_NS" wait --for=condition=Ready pod -l "app.kubernetes.io/instance=$NAME" --timeout="$((end - $(date +%s)))s" \
    >>"$OUT/run.log" 2>&1
}

cell_timeline() {
  local cd="$OUT/timeline" k i order name rate t0 t1 phases seed
  mkdir -p "$cd"
  log "timeline: warm-up, then two orders of idle, steady and burst"
  sampler_start /work/timeline-samples.jsonl
  stage "$cd/warmup" "warmup:$(cj 'c["timeline"]["warmup_rps"]'):$(cj 'c["timeline"]["warmup_s"]')" \
    "$(cj 'c["timeline"]["seed_base"]')" gateway tl-warmup || log "timeline warm-up exited non-zero"
  drain || stop "the engine did not drain after the timeline warm-up"
  for k in 1 2; do
    order="$(cj "' '.join(c['timeline']['orders'][$((k - 1))])")"
    phases="["
    i=0
    for name in $order; do
      i=$((i + 1))
      rate="$(cj "c['timeline']['rates_rps']['$name']")"
      t0="$(pod_now)"
      if [[ "$(cj "c['timeline']['rates_rps']['$name'] == 0")" == True ]]; then
        sleep "$(cj 'c["timeline"]["phase_s"]')"
      else
        seed=$(($(cj 'c["timeline"]["seed_base"]') + 10 * k + i))
        stage "$cd/order$k/$name" "$name:$rate:$(cj 'c["timeline"]["phase_s"]')" "$seed" gateway "tl-$k-$name" ||
          log "timeline $k/$name exited non-zero"
        # A request the client gave up on can still be in the engine, and the next phase would measure it.
        engine_idle || stop "the engine did not drain after timeline $k/$name"
      fi
      t1="$(pod_now)"
      phases+="{\"name\": \"$name\", \"rate_rps\": $rate, \"start\": $t0, \"end\": $t1},"
    done
    mkdir -p "$cd/order$k"
    printf '%s]\n' "${phases%,}" >"$cd/order$k/phases.json"
  done
  sampler_stop /work/timeline-samples.jsonl "$cd/samples.jsonl"
  k -n "$SERVE_NS" get pod -l "app.kubernetes.io/instance=$NAME" -o json 2>>"$OUT/run.log" |
    python3 -c 'import json,sys; i=json.load(sys.stdin)["items"]; sys.exit("%d engine Pods" % len(i)) if len(i) != 1 else json.dump(i[0], sys.stdout)' \
      >"$cd/engine-pod.json" || log "the engine Pod could not be recorded as one Pod"
  python3 -I "$PIN/experiments/gpu-observability-timeline/timeline.py" score "$PIN/contract.json" "$cd" >"$cd/score.txt" 2>&1
  printf '%s\n' "$?" >"$cd/score-exit.txt"
  log "timeline: $(head -1 "$cd/score.txt")"
}

cell_ladder() {
  local cd="$OUT/ladder" step kind need rc
  local L="$PIN/experiments/gateway-sustained-capacity/ladder.py"
  mkdir -p "$cd"
  local began budget
  began=$(date +%s)
  budget="$(cj 'c["ladder"]["budget_s"]')"
  while :; do
    if (($(date +%s) - began > budget)); then
      log "ladder: past its ${budget}s budget; stopping here"
      printf 'budget\n' >"$cd/STOPPED-AT-BUDGET"
      break
    fi
    step="$(python3 -I "$L" next "$PIN/contract.json" "$cd")" || stop "the ladder could not choose its next step"
    kind="$(jq -r .kind <<<"$step")"
    [[ "$kind" == "done" ]] && { log "ladder: $(jq -r .why <<<"$step")"; break; }
    if [[ "$kind" == hold ]]; then
      need=$(($(cj 'c["ladder"]["hold_s"]') + $(cj 'c["ladder"]["drain_gauge_timeout_s"]') + $(cj 'c["ladder"]["drain_idle_s"]') + 120))
    else
      need=$(($(cj 'c["overload"]["baseline_s"] + c["overload"]["overload_s"] + c["overload"]["recovery_s"]') + 300))
    fi
    if (($(left) < need)); then
      log "ladder: $(left)s left before the teardown reserve, short of the ${need}s the next $kind needs; stopping here"
      printf 'deadline before %s\n' "$step" >"$cd/STOPPED-AT-DEADLINE"
      break
    fi
    log "ladder: $step"
    local dir path
    dir="$cd/$(jq -r .dir <<<"$step")"
    path="$(jq -r .path <<<"$step")"
    [[ "$kind" == cycle ]] && sampler_start "/work/$(jq -r .request_id_prefix <<<"$step")-samples.jsonl"
    stage "$dir" "$(jq -r .segments <<<"$step")" "$(jq -r .seed <<<"$step")" "$path" "$(jq -r .request_id_prefix <<<"$step")"
    rc=$?
    [[ "$kind" == cycle ]] && sampler_stop "/work/$(jq -r .request_id_prefix <<<"$step")-samples.jsonl" "$dir/samples.jsonl"
    # A stage capacityrun could not reconcile is evidence of nothing, and the ladder would choose again on its absence.
    ((rc == 0)) || stop "$kind $(jq -r .request_id_prefix <<<"$step") exited $rc; see run.log"
    python3 -I "$L" "$kind" "$PIN/contract.json" "$dir" >>"$OUT/run.log" 2>&1 || stop "the $kind scorer refused $dir"
    log "ladder: $(tail -1 "$OUT/run.log")"
    # The stages already scored stand, so the ladder ends here and still writes its report.
    drain || {
      log "ladder: the engine did not drain after $step; stopping here"
      printf 'undrained after %s\n' "$step" >"$cd/STOPPED-UNDRAINED"
      break
    }
  done
  python3 -I "$L" report "$PIN/contract.json" "$cd" >"$cd/report.txt" 2>&1
  printf '%s\n' "$?" >"$cd/report-exit.txt"
  log "ladder: $(tr '\n' ';' <"$cd/report.txt")"
}

run() {
  : "${STUDY_DEADLINE:?STUDY_DEADLINE must be set for run}"
  [[ "$HERE" == "$PIN/hack/eks-serve/observe-study" ]] || stop "run must be the pinned copy at $PIN, not $HERE"
  log "run on $CONTEXT until $(date -u -d "@$STUDY_DEADLINE" +%H:%M:%SZ) less ${TEARDOWN_RESERVE}s"
  engine_ready || {
    k -n "$SERVE_NS" describe pod -l "app.kubernetes.io/instance=$NAME" >"$OUT/engine-describe.txt" 2>&1 || true
    stop "the engine was not Ready within $ENGINE_WAIT_S s (engine-describe.txt)"
  }
  k -n "$SERVE_NS" get deploy "$NAME" -o json >"$OUT/engine-deployment.json" 2>>"$OUT/run.log" || true
  cell_timeline
  cell_ladder
  local t l
  t="$(cat "$OUT/timeline/score-exit.txt")"
  l="$(cat "$OUT/ladder/report-exit.txt")"
  log "scores: timeline exit $t, ladder report exit $l"
  ((t == 2)) && return 2
  return 0
}

case "$SUB" in
  prepare) prepare ;;
  run)
    PIN="$OUT/tooling"
    run
    ;;
  *)
    echo "usage: run.sh prepare|run" >&2
    exit 2
    ;;
esac
